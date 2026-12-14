// Copyright 2025 The Atlas Operator Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"ariga.io/atlas/atlasexec"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	dbv1alpha1 "github.com/ariga/atlas-operator/api/v1alpha1"
)

// The manager cancels the reconcile context on shutdown, and the Atlas CLI is
// asked to stop with SIGTERM. These tests cover what each controller records
// then: nothing for a run that was interrupted, and the result of a run that
// finished before the signal.

type (
	// doneCtxClient behaves like the real client on a done context: it rejects a
	// status write on the client side, before any request reaches the API server.
	// A fake client has no rate limiter and accepts the write.
	doneCtxClient struct{ client.Client }
	doneCtxStatus struct{ client.SubResourceWriter }
	// cancelAfter cancels the context of the reconcile once a command returned,
	// like a shutdown that arrives just after the run finished.
	cancelAfter struct {
		AtlasExec
		cancel context.CancelFunc
	}
	// hangingScan blocks the scan until its context is done, like a CLI that
	// was asked to stop.
	hangingScan struct{ AtlasExec }
)

// Get hands out a copy, as the real client does, so that a change made by the
// reconciler reaches the stored object only through a write.
func (c doneCtxClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(obj.DeepCopyObject()).Elem())
	return nil
}

func (c doneCtxClient) Status() client.SubResourceWriter {
	return doneCtxStatus{c.Client.Status()}
}

func (s doneCtxStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("client rate limiter Wait returned an error: %w", err)
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}

func (c cancelAfter) MigrateApplySlice(ctx context.Context, p *atlasexec.MigrateApplyParams) ([]*atlasexec.MigrateApply, error) {
	defer c.cancel()
	return c.AtlasExec.MigrateApplySlice(ctx, p)
}

func (c cancelAfter) MigrateDriftSlice(ctx context.Context, p *atlasexec.MigrateDriftParams) ([]*atlasexec.MigrateDrift, error) {
	defer c.cancel()
	return c.AtlasExec.MigrateDriftSlice(ctx, p)
}

func (h hangingScan) SecurityScan(ctx context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
	<-ctx.Done()
	return nil, errors.New("signal: terminated")
}

// stopSoon returns a context that is cancelled shortly after, and a function
// that fails the test if it was not.
func stopSoon(t *testing.T) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	t.Cleanup(cancel)
	return ctx, func() {
		t.Helper()
		require.Error(t, ctx.Err(), "the test must cancel the context during the run")
	}
}

// interruptedReport is what atlasexec returns for a run that the CLI stopped
// after the SIGTERM of a deadline: the notice, then the whole JSON report.
func interruptedReport() error {
	return &atlasexec.Error{Stdout: interruptNotice + "\n" +
		`{"Driver":"postgres","URL":{"Host":"db.internal:5432","Path":"/app"},"Pending":[{"Name":"1_users.sql"}]}`}
}

func TestCLIMessage(t *testing.T) {
	const fixed = "the Atlas CLI was interrupted before it finished"
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"plain", errors.New("boom"), "boom"},
		{"stderr", &atlasexec.Error{Stderr: "boom", Stdout: "out"}, "boom"},
		{"stdout without notice", &atlasexec.Error{Stdout: "out"}, "out"},
		{"notice", interruptedReport(), fixed},
		{"notice with a leading newline", &atlasexec.Error{Stdout: "\n" + interruptNotice + "\n{}"}, fixed},
		{"wrapped", fmt.Errorf("applying: %w", transient(interruptedReport())), fixed},
		// A CLI that wrote to stderr as well has a message of its own.
		{"notice and stderr", &atlasexec.Error{Stdout: interruptNotice + "\n{}", Stderr: "boom"}, "boom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, cliMessage(tt.err))
		})
	}
}

func TestInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	require.False(t, interrupted(ctx))
	cancel()
	require.True(t, interrupted(ctx))
	// A deadline is a failure of the run, not a shutdown.
	ctx, cancel = context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	require.False(t, interrupted(ctx))
}

// newShutdownMigration returns a migration test whose resource has a pending
// version, and a CLI mock for it. Its client rejects a status write on a done context.
func newShutdownMigration(t *testing.T) (*migrationTest, *mockAtlasExec) {
	tt := newMigrationTest(t)
	tt.initDefaultMigrationDir()
	mock := &mockAtlasExec{}
	mock.status.res = &atlasexec.MigrateStatus{Pending: []atlasexec.File{{Name: "20230412003626_create_foo.sql", Version: "20230412003626"}}}
	mock.whoami.res = &atlasexec.WhoAmI{}
	tt.r.atlasClient = func(string, *Cloud, string) (AtlasExec, error) { return mock, nil }
	tt.r.Client = doneCtxClient{tt.k8s}
	tt.k8s.put(&dbv1alpha1.AtlasMigration{
		ObjectMeta: migrationObjmeta(),
		Spec: dbv1alpha1.AtlasMigrationSpec{
			TargetSpec: dbv1alpha1.TargetSpec{URL: "sqlite://file?mode=memory"},
			DevURL:     "sqlite://dev?mode=memory",
			Dir:        dbv1alpha1.Dir{ConfigMapRef: &corev1.LocalObjectReference{Name: "my-configmap"}},
		},
		Status: dbv1alpha1.AtlasMigrationStatus{
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}},
		},
	})
	return tt, mock
}

// An interrupted migration records nothing: no failure, no Event, and the
// status stays as it was, so the next start resumes from it.
func TestMigration_InterruptedRecordsNothing(t *testing.T) {
	tt, mock := newShutdownMigration(t)
	mock.apply.hang = true // until the context is done, then the CLI's error
	mock.apply.err = errors.New("signal: terminated")
	ctx, cancelled := stopSoon(t)
	res, err := tt.r.Reconcile(ctx, migrationReq())
	cancelled()
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	st := tt.status()
	require.Equal(t, "Reconciling", getReadyCondition(t, st.Conditions).Reason)
	require.Zero(t, st.Failed)
	require.Empty(t, tt.events())
}

// A resource that is Ready, with its data unchanged, and has a version pending
// is left exactly as it was when its apply is interrupted: still Ready at the
// version it applied. (When the data changed, a Ready resource first becomes
// Reconciling, which is written and covered above.)
func TestMigration_InterruptedWhileReadyKeepsTheStatus(t *testing.T) {
	tt, mock := newShutdownMigration(t)
	// The first run applies the pending version: Ready, with the current hash.
	mock.apply.res = []*atlasexec.MigrateApply{{Target: "20230412003626", End: time.Now()}}
	_, err := tt.r.Reconcile(context.Background(), migrationReq())
	require.NoError(t, err)
	before := tt.status()
	require.Equal(t, dbv1alpha1.ReasonApplied, getReadyCondition(t, before.Conditions).Reason)
	tt.events()
	// A version is pending again, and the shutdown arrives during its apply.
	mock.apply.res, mock.apply.hang, mock.apply.err = nil, true, errors.New("signal: terminated")
	ctx, cancelled := stopSoon(t)
	res, err := tt.r.Reconcile(ctx, migrationReq())
	cancelled()
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	require.Equal(t, before, tt.status())
	require.Empty(t, tt.events())
}

// A migration that finished before the signal is recorded, although the context
// of the reconcile is done by the time the status is written.
func TestMigration_FinishedBeforeShutdownIsRecorded(t *testing.T) {
	tt, mock := newShutdownMigration(t)
	mock.apply.res = []*atlasexec.MigrateApply{{Target: "20230412003626", End: time.Now()}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tt.r.atlasClient = func(string, *Cloud, string) (AtlasExec, error) { return cancelAfter{mock, cancel}, nil }
	_, err := tt.r.Reconcile(ctx, migrationReq())
	require.NoError(t, err)
	require.Error(t, ctx.Err(), "the test must cancel the context after the run")
	st := tt.status()
	require.Equal(t, dbv1alpha1.ReasonApplied, getReadyCondition(t, st.Conditions).Reason)
	require.Equal(t, "20230412003626", st.LastAppliedVersion)
}

// The CLI of a run that was stopped by a deadline, not by a shutdown, prints
// its report to stdout. That report is not a message for a status or an Event.
func TestMigration_StoppedCLIReportIsNotTheMessage(t *testing.T) {
	tt, mock := newShutdownMigration(t)
	mock.apply.err = interruptedReport()
	res, err := tt.r.Reconcile(context.Background(), migrationReq())
	require.NoError(t, err)
	require.NotZero(t, res.RequeueAfter, "a failure that is not a shutdown is retried")
	st := tt.status()
	cond := getReadyCondition(t, st.Conditions)
	require.Equal(t, dbv1alpha1.ReasonMigrating, cond.Reason)
	require.Equal(t, "the Atlas CLI was interrupted before it finished", cond.Message)
	require.Equal(t, 1, st.Failed)
	require.Equal(t, []string{"Warning TransientErr the Atlas CLI was interrupted before it finished"}, tt.events())
}

func newShutdownDrift(t *testing.T, check *dbv1alpha1.AtlasDriftCheck, mock AtlasExec) (*helper, *AtlasDriftCheckReconciler) {
	var r *AtlasDriftCheckReconciler
	m, _ := mock.(*mockAtlasExec)
	h, _ := newRunner(func(mgr Manager, prewarmDevDB bool) *AtlasDriftCheckReconciler {
		r = NewAtlasDriftCheckReconciler(mgr, prewarmDevDB)
		r.jitter = func(d time.Duration) time.Duration { return d }
		r.Client = doneCtxClient{r.Client}
		return r
	}, func(cb *fake.ClientBuilder) {
		cb.WithStatusSubresource(check)
		cb.WithObjects(check, driftTarget(), driftTokenSecret())
	}, m)
	if m == nil {
		r.SetAtlasClient(func(string, *Cloud, string) (AtlasExec, error) { return mock, nil })
	}
	return h, r
}

// An interrupted check keeps the previous result: the drift verdict does not
// flip to Unknown, there is no Event, and the "timed out" text is not used.
func TestDriftCheck_InterruptedKeepsThePreviousResult(t *testing.T) {
	var (
		check = driftCheckObj()
		mock  = &mockAtlasExec{}
		res   = &dbv1alpha1.AtlasDriftCheck{ObjectMeta: check.ObjectMeta}
	)
	mock.drift.res = []*atlasexec.MigrateDrift{{Mode: "registry", Version: "2"}}
	h, r := newShutdownDrift(t, check, mock)
	_, err := r.Reconcile(context.Background(), request(check))
	require.NoError(t, err)
	h.get(t, res)
	requireCond(t, res, "Drifted", metav1.ConditionFalse, dbv1alpha1.ReasonNoDrift)
	before := res.Status.DeepCopy()

	mock.drift.res, mock.drift.hang = nil, true
	mock.drift.err = interruptedReport() // what atlasexec returns: the undecoded report
	ctx, cancelled := stopSoon(t)
	result, err := r.Reconcile(ctx, request(check))
	cancelled()
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	h.get(t, res)
	require.Equal(t, *before, res.Status)
	require.Empty(t, h.events())
}

// A check that ran out of time is a failure of the check, and says so without
// the report that the CLI printed.
func TestDriftCheck_TimeoutHidesTheCLIReport(t *testing.T) {
	var (
		check = driftCheckObj()
		mock  = &mockAtlasExec{}
		res   = &dbv1alpha1.AtlasDriftCheck{ObjectMeta: check.ObjectMeta}
	)
	check.Spec.Timeout = metav1.Duration{Duration: time.Millisecond}
	mock.drift.hang = true
	mock.drift.err = interruptedReport()
	h, r := newShutdownDrift(t, check, mock)
	result, err := r.Reconcile(context.Background(), request(check))
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: transientDriftRetry}, result)
	h.get(t, res)
	requireCond(t, res, "Ready", metav1.ConditionFalse, dbv1alpha1.ReasonCheckFailed)
	require.Equal(t, "the drift check timed out: the Atlas CLI was interrupted before it finished", driftCond(t, res, "Ready").Message)
	require.Equal(t, []string{"Warning CheckFailed the drift check timed out: the Atlas CLI was interrupted before it finished"}, h.events())
}

// The CLI that a deadline stopped leaves its report on stdout, with or without
// the notice, and atlasexec does not decode it: it is never the message.
func TestDriftCheck_TimeoutNeverUsesStdout(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"report without the notice", &atlasexec.Error{Stdout: `{"URL":"postgres://db.internal:5432/app","Error":"boom"}`},
			"the drift check timed out: the Atlas CLI was interrupted before it finished"},
		{"no output", &atlasexec.Error{}, "the drift check timed out: the Atlas CLI was interrupted before it finished"},
		{"stderr", &atlasexec.Error{Stdout: "{}", Stderr: "dial tcp: lookup db: no such host"},
			"the drift check timed out: dial tcp: lookup db: no such host"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				check = driftCheckObj()
				mock  = &mockAtlasExec{}
				res   = &dbv1alpha1.AtlasDriftCheck{ObjectMeta: check.ObjectMeta}
			)
			check.Spec.Timeout = metav1.Duration{Duration: time.Millisecond}
			mock.drift.hang = true
			mock.drift.err = tt.err
			h, r := newShutdownDrift(t, check, mock)
			_, err := r.Reconcile(context.Background(), request(check))
			require.NoError(t, err)
			h.get(t, res)
			require.Equal(t, tt.want, driftCond(t, res, "Ready").Message)
			require.Equal(t, []string{"Warning CheckFailed " + tt.want}, h.events())
		})
	}
}

// A check that finished before the signal is recorded.
func TestDriftCheck_FinishedBeforeShutdownIsRecorded(t *testing.T) {
	var (
		check = driftCheckObj()
		mock  = &mockAtlasExec{}
		res   = &dbv1alpha1.AtlasDriftCheck{ObjectMeta: check.ObjectMeta}
	)
	mock.drift.res = []*atlasexec.MigrateDrift{{Mode: "registry", Version: "2"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, r := newShutdownDrift(t, check, cancelAfter{AtlasExec: mock, cancel: cancel})
	_, err := r.Reconcile(ctx, request(check))
	require.NoError(t, err)
	require.Error(t, ctx.Err(), "the test must cancel the context after the run")
	h.get(t, res)
	requireCond(t, res, "Drifted", metav1.ConditionFalse, dbv1alpha1.ReasonNoDrift)
	require.Equal(t, "2", res.Status.Version)
}

// An interrupted schema apply records nothing, whether the resource was not
// ready or was Ready at an older version.
func TestSchema_InterruptedRecordsNothing(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status dbv1alpha1.AtlasSchemaStatus
	}{
		{"not ready", dbv1alpha1.AtlasSchemaStatus{
			LastApplied: 1,
			Conditions:  []metav1.Condition{{Type: schemaReadyCond, Status: metav1.ConditionFalse, Reason: "Reconciling"}},
		}},
		{"ready", dbv1alpha1.AtlasSchemaStatus{
			LastApplied:  1,
			ObservedHash: "hash", // what the mocked inspect returns: nothing changed in the database
			Conditions:   []metav1.Condition{{Type: schemaReadyCond, Status: metav1.ConditionTrue, Reason: dbv1alpha1.ReasonApplied}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				meta = objmeta()
				obj  = &dbv1alpha1.AtlasSchema{
					ObjectMeta: meta,
					Spec: dbv1alpha1.AtlasSchemaSpec{
						TargetSpec: dbv1alpha1.TargetSpec{URL: "postgres://root:pass@db:5432/app?search_path=public&sslmode=disable"},
						DevURL:     "postgres://root:pass@devdb:5432/dev?search_path=public&sslmode=disable",
						Schema:     dbv1alpha1.Schema{SQL: "CREATE TABLE foo(id INT PRIMARY KEY);"},
					},
					Status: tt.status,
				}
				mock = &mockAtlasExec{}
				r    *AtlasSchemaReconciler
			)
			obj.Generation = 2
			mock.whoami.err = atlasexec.ErrRequireLogin
			mock.schemaInspect.res = new("hash")
			mock.schemaApply.hang = true
			mock.schemaApply.err = errors.New("signal: terminated")
			h, _ := newRunner(func(m Manager, prewarmDevDB bool) *AtlasSchemaReconciler {
				r = NewAtlasSchemaReconciler(m, prewarmDevDB)
				r.Client = doneCtxClient{r.Client}
				return r
			}, func(cb *fake.ClientBuilder) {
				cb.WithStatusSubresource(obj)
				cb.WithObjects(obj)
			}, mock)
			res := &dbv1alpha1.AtlasSchema{ObjectMeta: meta}
			h.get(t, res)
			before := res.Status.DeepCopy()
			ctx, cancelled := stopSoon(t)
			result, err := r.Reconcile(ctx, request(obj))
			cancelled()
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, result)
			h.get(t, res)
			require.Equal(t, *before, res.Status)
			require.Empty(t, h.events())
		})
	}
}

// An interrupted scan is not a failed attempt: nothing counts against the
// retries, no Event is recorded, and the next start scans.
func TestSecurityScan_InterruptedIsNotAFailure(t *testing.T) {
	obj := scanObject()
	obj.Spec.Schedule, obj.Spec.Triggers, obj.Spec.Policy = "", nil, nil
	st := newScanTest(t, obj, scanSecrets()...)
	st.reconcile() // the first visit
	st.h.events()
	st.r.Client = doneCtxClient{st.r.Client}
	st.r.SetAtlasClient(func(string, *Cloud, string) (AtlasExec, error) { return hangingScan{st.mock}, nil })
	ctx, cancelled := stopSoon(t)
	result, err := st.r.Reconcile(ctx, request(obj))
	cancelled()
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	res := st.get()
	require.Zero(t, res.Status.Failed)
	require.NotEqual(t, dbv1alpha1.ReasonScanFailed, cond(t, res, "Ready").Reason)
	require.Empty(t, st.h.events())

	// The next start scans, and the interrupted attempt is not a failure.
	st.r.Client = st.r.Client.(doneCtxClient).Client
	st.r.SetAtlasClient(func(string, *Cloud, string) (AtlasExec, error) { return st.mock, nil })
	st.mock.securityScan.res = scanTarget()
	_, res = st.reconcile()
	require.Zero(t, res.Status.Failed)
	require.Equal(t, dbv1alpha1.ReasonScanned, cond(t, res, "Ready").Reason)

	// A scan of new inputs that is interrupted leaves the previous one in place.
	st.h.patch(t, &dbv1alpha1.AtlasSecurityScan{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "test", Generation: 2}})
	st.h.events()
	st.r.Client = doneCtxClient{st.r.Client}
	st.r.SetAtlasClient(func(string, *Cloud, string) (AtlasExec, error) { return hangingScan{st.mock}, nil })
	ctx, cancelled = stopSoon(t)
	_, err = st.r.Reconcile(ctx, request(obj))
	cancelled()
	require.NoError(t, err)
	res = st.get()
	require.Zero(t, res.Status.Failed)
	require.Equal(t, dbv1alpha1.ReasonScanned, cond(t, res, "Ready").Reason)
	require.Empty(t, st.h.events())
}
