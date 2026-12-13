// Copyright 2026 The Atlas Operator Authors.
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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ariga.io/atlas/atlasexec"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	dbv1alpha1 "github.com/ariga/atlas-operator/api/v1alpha1"
)

// runnerTest is a fake cluster running AtlasSchema in pod execution mode, with
// a results server listening on the loopback interface.
type runnerTest struct {
	t    *testing.T
	c    client.Client
	r    *AtlasSchemaReconciler
	rec  *record.FakeRecorder
	obj  *dbv1alpha1.AtlasSchema
	pki  *RunnerPKI
	addr string
}

// newTestPKI returns a new runner PKI.
func newTestPKI(t *testing.T) *RunnerPKI {
	t.Helper()
	certPEM, keyPEM, err := newCA()
	require.NoError(t, err)
	pki, err := parseRunnerPKI(certPEM, keyPEM)
	require.NoError(t, err)
	return pki
}

// startResultsServer starts a results server on the loopback interface and
// returns its address.
func startResultsServer(t *testing.T, pki *RunnerPKI, c client.Client, scheme *runtime.Scheme) string {
	t.Helper()
	tlsConfig, err := pki.ServerTLS([]string{"localhost"})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewResultsServer("", tlsConfig, c, c, scheme).serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	_, port, err := net.SplitHostPort(lis.Addr().String())
	require.NoError(t, err)
	return net.JoinHostPort("localhost", port)
}

func newRunnerTest(t *testing.T, obj *dbv1alpha1.AtlasSchema, objs ...client.Object) *runnerTest {
	t.Helper()
	// The runner pods run in the test process, with a HOME of their own.
	t.Setenv("HOME", t.TempDir())
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, dbv1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(obj).
		WithObjects(append(objs, obj)...).
		Build()
	rec := record.NewFakeRecorder(100)
	r := NewAtlasSchemaReconciler(&mockManager{client: c, recorder: rec, scheme: scheme}, true)
	r.SetAtlasClient(func(string, *Cloud, string) (AtlasExec, error) {
		t.Fatal("pod execution mode must not run the Atlas CLI in the controller")
		return nil, nil
	})
	pki := newTestPKI(t)
	addr := startResultsServer(t, pki, c, scheme)
	r.UseRunnerPods(RunnerOptions{Image: "arigaio/atlas-operator:test", ImagePullPolicy: corev1.PullIfNotPresent, ResultsAddress: addr, PKI: pki})
	return &runnerTest{t: t, c: c, r: r, rec: rec, obj: obj, pki: pki, addr: addr}
}

// reconcile reconciles the resource and returns it as stored after the reconcile.
func (rt *runnerTest) reconcile() (ctrl.Result, *dbv1alpha1.AtlasSchema) {
	rt.t.Helper()
	res, err := rt.r.Reconcile(context.Background(), request(rt.obj))
	require.NoError(rt.t, err)
	return res, rt.get()
}

func (rt *runnerTest) get() *dbv1alpha1.AtlasSchema {
	rt.t.Helper()
	res := &dbv1alpha1.AtlasSchema{}
	require.NoError(rt.t, rt.c.Get(context.Background(), client.ObjectKeyFromObject(rt.obj), res))
	return res
}

func (rt *runnerTest) jobs() []batchv1.Job {
	rt.t.Helper()
	l := &batchv1.JobList{}
	require.NoError(rt.t, rt.c.List(context.Background(), l, client.InNamespace(rt.obj.Namespace)))
	return l.Items
}

func (rt *runnerTest) job(name string) *batchv1.Job {
	rt.t.Helper()
	j := &batchv1.Job{}
	require.NoError(rt.t, rt.c.Get(context.Background(), types.NamespacedName{Namespace: rt.obj.Namespace, Name: name}, j))
	return j
}

// report plays the runner of a Job: it runs the input of the Job with the Atlas
// CLI, and reports the result over gRPC with the certificate of the run. It
// returns the error of the report.
func (rt *runnerTest) report(name string, tamper func(*SchemaRunResult)) error {
	rt.t.Helper()
	ctx := context.Background()
	dir := rt.mountInput(rt.job(name))
	in, err := ReadRunInput(filepath.Join(dir, runnerInputFile))
	require.NoError(rt.t, err)
	require.Equal(rt.t, rt.addr, in.ResultsAddress)
	out := RunSchema(ctx, in, NewRunnerAtlasExec)
	if tamper != nil {
		tamper(out)
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return ReportRunResult(rctx, dir, in.ResultsAddress, out)
}

// complete plays the runner pod of a Job, and marks the Job as complete. It
// returns the error of the report.
func (rt *runnerTest) complete(name string, tamper func(*SchemaRunResult)) error {
	rt.t.Helper()
	err := rt.report(name, tamper)
	rt.finish(rt.job(name), nil, batchv1.JobComplete, time.Now())
	return err
}

// mountInput writes the input Secret of a Job to a directory, like the kubelet
// mounts it in the runner pod.
func (rt *runnerTest) mountInput(job *batchv1.Job) string {
	rt.t.Helper()
	secret := &corev1.Secret{}
	require.NoError(rt.t, rt.c.Get(context.Background(), types.NamespacedName{Namespace: job.Namespace, Name: job.Name}, secret))
	dir := rt.t.TempDir()
	for k, v := range secret.Data {
		require.NoError(rt.t, os.WriteFile(filepath.Join(dir, k), v, 0o600))
	}
	return dir
}

// finish creates the pod of the Job with its runner in the given state (exited
// with code 0 if nil), and marks the Job as finished at the given time.
func (rt *runnerTest) finish(job *batchv1.Job, state *corev1.ContainerState, cond batchv1.JobConditionType, at time.Time) {
	rt.t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-pod",
			Namespace: job.Namespace,
			Labels:    job.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: ptr.To(true),
			}},
		},
		Spec: job.Spec.Template.Spec,
	}
	require.NoError(rt.t, rt.c.Create(ctx, pod))
	if state == nil {
		state = &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
	}
	switch t := state.Terminated; {
	case t == nil:
		pod.Status.Phase = corev1.PodRunning
	case t.ExitCode == 0:
		pod.Status.Phase = corev1.PodSucceeded
	default:
		pod.Status.Phase = corev1.PodFailed
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: runnerContainer, State: *state}}
	require.NoError(rt.t, rt.c.Status().Update(ctx, pod))
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
		Type: cond, Status: corev1.ConditionTrue, Reason: "Test", Message: "finished", LastTransitionTime: metav1.NewTime(at),
	})
	require.NoError(rt.t, rt.c.Status().Update(ctx, job))
}

func (rt *runnerTest) events() []string {
	var ev []string
	for {
		select {
		case e := <-rt.rec.Events:
			ev = append(ev, e)
		default:
			return ev
		}
	}
}

func runnerSchema() *dbv1alpha1.AtlasSchema {
	return &dbv1alpha1.AtlasSchema{
		ObjectMeta: metav1.ObjectMeta{Name: "my-atlas-schema", Namespace: "test", UID: "schema-uid", Generation: 1},
		Spec: dbv1alpha1.AtlasSchemaSpec{
			TargetSpec: dbv1alpha1.TargetSpec{URL: "sqlite://file?mode=memory"},
			DevURL:     "sqlite://dev?mode=memory",
			Schema:     dbv1alpha1.Schema{SQL: "CREATE TABLE foo (id INT PRIMARY KEY);"},
		},
	}
}

func readyCondition(t *testing.T, res *dbv1alpha1.AtlasSchema) *metav1.Condition {
	t.Helper()
	c := apimeta.FindStatusCondition(res.Status.Conditions, "Ready")
	require.NotNil(t, c, "Ready condition not found")
	return c
}

func TestSchemaRunner_Lifecycle(t *testing.T) {
	obj := runnerSchema()
	obj.Spec.Runner = &dbv1alpha1.RunnerSpec{ServiceAccountName: "atlas"}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "atlas", Namespace: "test"}}
	rt := newRunnerTest(t, obj, sa)

	// The first reconcile creates the conditions.
	result, res := rt.reconcile()
	require.Equal(t, ctrl.Result{Requeue: true}, result) //nolint:staticcheck
	require.Equal(t, dbv1alpha1.ReasonReconciling, readyCondition(t, res).Reason)

	// The ServiceAccount is not allowed: no Job starts, and it is checked again later.
	result, res = rt.reconcile()
	require.Equal(t, ctrl.Result{RequeueAfter: maxPendingDuration}, result)
	require.Equal(t, dbv1alpha1.ReasonRunnerServiceAccountNotAllowed, readyCondition(t, res).Reason)
	require.Empty(t, rt.jobs())

	// A namespace admin allows the ServiceAccount.
	sa.Labels = map[string]string{dbv1alpha1.LabelRunnerAllowed: dbv1alpha1.RunnerAllowedValue}
	require.NoError(t, rt.c.Update(context.Background(), sa))
	result, res = rt.reconcile()
	require.Equal(t, ctrl.Result{}, result)
	require.Equal(t, dbv1alpha1.ReasonReconciling, readyCondition(t, res).Reason)
	require.Len(t, rt.jobs(), 1)
	job := rt.jobs()[0]
	require.Equal(t, job.Name, res.Status.Runner.Job)
	require.True(t, metav1.IsControlledBy(&job, res))
	spec := job.Spec.Template.Spec
	require.Equal(t, "atlas", spec.ServiceAccountName)
	require.False(t, *spec.AutomountServiceAccountToken)
	require.Equal(t, int32(0), *job.Spec.BackoffLimit)
	require.Equal(t, runnerDeadline, *job.Spec.ActiveDeadlineSeconds)
	require.True(t, *spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem)
	require.Equal(t, []corev1.Capability{"ALL"}, spec.Containers[0].SecurityContext.Capabilities.Drop)
	require.Equal(t, "arigaio/atlas-operator:test", spec.Containers[0].Image)
	require.Equal(t, job.Name, spec.Volumes[0].Secret.SecretName)

	// The run is in progress: the controller waits for the Job.
	result, res = rt.reconcile()
	require.Equal(t, ctrl.Result{}, result)
	require.Equal(t, job.Name, res.Status.Runner.Job)
	require.Len(t, rt.jobs(), 1)

	// The run ends: its result is applied to the resource.
	rt.events()
	require.NoError(t, rt.complete(job.Name, nil))
	result, res = rt.reconcile()
	require.Equal(t, ctrl.Result{RequeueAfter: recheckDelay}, result)
	require.True(t, res.IsReady())
	require.Equal(t, dbv1alpha1.ReasonApplied, readyCondition(t, res).Reason)
	require.NotEmpty(t, res.Status.ObservedHash)
	require.NotZero(t, res.Status.LastApplied)
	require.Empty(t, res.Status.Runner.Job)
	require.NotEmpty(t, res.Status.Runner.Fingerprint)
	require.Nil(t, res.Status.Runner.RetryAt)
	require.Contains(t, rt.events(), "Normal Applied Applied schema")

	// Nothing changed: no new run.
	result, _ = rt.reconcile()
	require.Equal(t, ctrl.Result{}, result)
	require.Len(t, rt.jobs(), 1)

	// The desired schema changes: a new run starts.
	res = rt.get()
	res.Spec.Schema.SQL = "CREATE TABLE foo (id INT PRIMARY KEY, c1 INT NULL);"
	require.NoError(t, rt.c.Update(context.Background(), res))
	_, res = rt.reconcile()
	require.Len(t, rt.jobs(), 2)
	require.Equal(t, dbv1alpha1.ReasonReconciling, readyCondition(t, res).Reason)
	require.NoError(t, rt.complete(res.Status.Runner.Job, nil))
	_, res = rt.reconcile()
	require.True(t, res.IsReady())
	require.Contains(t, readyCondition(t, res).Message, "c1")
}

func TestSchemaRunner_FailedRunIsRetried(t *testing.T) {
	obj := runnerSchema()
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	job := rt.job(res.Status.Runner.Job)
	// The runner pod crashed without reporting a result.
	rt.finish(job, &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error", Message: "panic: something went wrong"}}, batchv1.JobFailed, time.Now())
	result, res := rt.reconcile()
	require.Equal(t, dbv1alpha1.ReasonRunnerFailed, readyCondition(t, res).Reason)
	msg := readyCondition(t, res).Message
	require.Contains(t, msg, "the runner reported no result")
	require.Contains(t, msg, "the Job failed: Test: finished")
	require.Contains(t, msg, "exit code 2, Error: panic: something went wrong")
	require.Equal(t, 1, res.Status.Failed)
	require.NotNil(t, res.Status.Runner.RetryAt)
	require.WithinDuration(t, time.Now().Add(backoffDelayAt(1)), res.Status.Runner.RetryAt.Time, 2*time.Second)
	require.Equal(t, recheckDelay, result.RequeueAfter)

	// Before the retry is due, no run starts.
	result, _ = rt.reconcile()
	require.Positive(t, result.RequeueAfter)
	require.Len(t, rt.jobs(), 1)

	// Once it is due, the run is retried.
	res = rt.get()
	res.Status.Runner.RetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	require.NoError(t, rt.c.Status().Update(context.Background(), res))
	_, res = rt.reconcile()
	require.Len(t, rt.jobs(), 2)
	// A retry keeps the result of the last run until the new one ends.
	require.Equal(t, dbv1alpha1.ReasonRunnerFailed, readyCondition(t, res).Reason)
	require.NoError(t, rt.complete(res.Status.Runner.Job, nil))
	_, res = rt.reconcile()
	require.True(t, res.IsReady())
	require.Zero(t, res.Status.Failed)
}

func TestSchemaRunner_UntrustedResult(t *testing.T) {
	for name, tc := range map[string]struct {
		tamper func(*SchemaRunResult)
		msg    string
		report string
	}{
		"other resource": {
			tamper: func(r *SchemaRunResult) { r.UID = "other-uid" },
			msg:    "the result belongs to another resource",
		},
		"other run": {
			// The results server refuses it: the certificate is of another run.
			tamper: func(r *SchemaRunResult) { r.RunID = "0000000000" },
			msg:    "the runner reported no result",
			report: "the result belongs to another run",
		},
		"invalid condition": {
			tamper: func(r *SchemaRunResult) {
				r.Status.Conditions = append(r.Status.Conditions, metav1.Condition{Type: "Ready", Status: "True", Reason: "not a reason!"})
			},
			msg: "reported an invalid status",
		},
		"invalid events": {
			// Events the API server would reject are dropped; the result is applied.
			tamper: func(r *SchemaRunResult) {
				r.Events = append(r.Events,
					RunEvent{Type: "Critical", Reason: "Forged", Message: "dropped"},
					RunEvent{Type: corev1.EventTypeWarning, Reason: "not a reason!", Message: "dropped"},
				)
			},
		},
		"unknown condition": {
			tamper: func(r *SchemaRunResult) {
				r.Status.Conditions = append(r.Status.Conditions, metav1.Condition{Type: "Admin", Status: "True", Reason: "Pwned"})
			},
			msg: "unexpected condition type",
		},
	} {
		t.Run(name, func(t *testing.T) {
			obj := runnerSchema()
			obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
			rt := newRunnerTest(t, obj)
			_, res := rt.reconcile()
			err := rt.complete(res.Status.Runner.Job, tc.tamper)
			if tc.report != "" {
				require.ErrorContains(t, err, tc.report)
			} else {
				require.NoError(t, err)
			}
			rt.events()
			_, res = rt.reconcile()
			if tc.msg == "" {
				require.True(t, res.IsReady())
				for _, e := range rt.events() {
					require.NotContains(t, e, "dropped")
				}
				return
			}
			require.False(t, res.IsReady())
			require.Equal(t, dbv1alpha1.ReasonRunnerFailed, readyCondition(t, res).Reason)
			require.Contains(t, readyCondition(t, res).Message, tc.msg)
		})
	}
}

func TestSchemaRunner_Resync(t *testing.T) {
	obj := runnerSchema()
	obj.Spec.Runner = &dbv1alpha1.RunnerSpec{ResyncInterval: &metav1.Duration{Duration: time.Hour}}
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	require.NoError(t, rt.complete(res.Status.Runner.Job, nil))
	result, res := rt.reconcile()
	require.True(t, res.IsReady())
	require.Equal(t, recheckDelay, result.RequeueAfter)
	// The next run is scheduled at the end of the interval.
	result, _ = rt.reconcile()
	require.InDelta(t, time.Hour, result.RequeueAfter, float64(time.Minute))
	result, _ = rt.reconcile()
	require.InDelta(t, time.Hour, result.RequeueAfter, float64(time.Minute))
	require.Len(t, rt.jobs(), 1)

	// The interval elapsed: a new run starts, and the resource stays ready meanwhile.
	res = rt.get()
	res.Status.Runner.LastRunTime = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
	require.NoError(t, rt.c.Status().Update(context.Background(), res))
	_, res = rt.reconcile()
	require.Len(t, rt.jobs(), 2)
	require.True(t, res.IsReady())
	require.NotEmpty(t, res.Status.Runner.Job)
}

func TestSchemaRunner_AdoptsUnrecordedRun(t *testing.T) {
	obj := runnerSchema()
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	name := res.Status.Runner.Job
	// The status update that recorded the run was lost.
	res.Status.Runner = nil
	require.NoError(t, rt.c.Status().Update(context.Background(), res))
	_, res = rt.reconcile()
	require.Equal(t, name, res.Status.Runner.Job)
	require.Len(t, rt.jobs(), 1)
}

func TestSchemaRunner_JobDeleted(t *testing.T) {
	obj := runnerSchema()
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	require.NoError(t, rt.c.Delete(context.Background(), rt.job(res.Status.Runner.Job)))
	result, res := rt.reconcile()
	require.Equal(t, dbv1alpha1.ReasonRunnerFailed, readyCondition(t, res).Reason)
	require.Contains(t, readyCondition(t, res).Message, "was deleted before it reported a result")
	require.Positive(t, result.RequeueAfter)
	require.Empty(t, res.Status.Runner.Job)
}

func TestSchemaRunner_JobSpec(t *testing.T) {
	obj := runnerSchema()
	obj.Name = strings.Repeat("a", 70)
	obj.Spec.Runner = &dbv1alpha1.RunnerSpec{
		ServiceAccountName:           "atlas",
		AutomountServiceAccountToken: ptr.To(true),
		ActiveDeadlineSeconds:        ptr.To(int64(60)),
		HomeVolumeClaim:              "atlas-home",
		Metadata: &dbv1alpha1.RunnerMetadata{
			Labels:      map[string]string{"team": "a", labelRunID: "spoofed"},
			Annotations: map[string]string{"example.com/role": "db"},
		},
		NodeSelector: map[string]string{"pool": "tools"},
	}
	r := &AtlasSchemaReconciler{runner: &RunnerOptions{Image: "img"}}
	job := r.runnerJob(obj, "0123456789", "fp")
	require.LessOrEqual(t, len(job.Name), 63)
	require.True(t, strings.HasSuffix(job.Name, "-0123456789"))
	require.Equal(t, "fp", job.Annotations[annoFingerprint])
	tpl := job.Spec.Template
	require.Equal(t, "a", tpl.Labels["team"])
	require.Equal(t, "0123456789", tpl.Labels[labelRunID], "operator labels take precedence")
	require.Equal(t, "db", tpl.Annotations["example.com/role"])
	require.True(t, *tpl.Spec.AutomountServiceAccountToken)
	require.Equal(t, int64(60), *job.Spec.ActiveDeadlineSeconds)
	require.Equal(t, runnerGracePeriod, *tpl.Spec.TerminationGracePeriodSeconds)
	require.Greater(t, time.Duration(runnerGracePeriod)*time.Second, RunnerReportTimeout, "the runner can report within its grace period")
	require.Equal(t, map[string]string{"pool": "tools"}, tpl.Spec.NodeSelector)
	home := tpl.Spec.Volumes[2]
	require.Equal(t, "atlas-home", home.PersistentVolumeClaim.ClaimName)
	mount := tpl.Spec.Containers[0].VolumeMounts[2]
	require.Equal(t, runnerHomeDir, mount.MountPath)
	require.Equal(t, "atlasschema/"+obj.Name, mount.SubPath)
}

func TestRunData_RoundTrip(t *testing.T) {
	cfg, diags := hclwrite.ParseConfig([]byte(`
variable "pass" {
  type = string
}
env "prod" {
  url = "postgres://u:${var.pass}@db:5432/app"
}
`), "", hcl.InitialPos)
	require.False(t, diags.HasErrors())
	d := &managedData{
		EnvName: "prod",
		URL:     must(url.Parse("postgres://user:p%40ss@db:5432/app?sslmode=disable")),
		DevURL:  "docker://postgres/15/dev",
		Schemas: []string{"public"},
		Policy:  &dbv1alpha1.Policy{Lint: &dbv1alpha1.Lint{Destructive: &dbv1alpha1.CheckConfig{Error: true}}},
		TxMode:  "file",
		Desired: &url.URL{Scheme: dbv1alpha1.SchemaTypeFile, Path: "schema.hcl"},
		Cloud:   &Cloud{Token: "token", Repo: "repo"},
		Config:  cfg,
		Vars:    atlasexec.Vars2{"pass": "secret", "tenants": []string{"a", "b"}},
		schema:  []byte(`schema "public" {}`),
	}
	var want bytes.Buffer
	require.NoError(t, d.render(&want))
	rd, err := newRunData(d)
	require.NoError(t, err)
	b, err := json.Marshal(rd)
	require.NoError(t, err)
	decoded := &runData{}
	require.NoError(t, json.Unmarshal(b, decoded))
	got, err := decoded.managedData()
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, got.render(&buf))
	require.Equal(t, want.String(), buf.String())
	require.Equal(t, d.Desired.Path, got.Desired.Path)
	require.Equal(t, d.schema, got.schema)
	require.Equal(t, d.Vars.AsArgs(), atlasexec.Vars2(got.Vars).AsArgs())
	// The fingerprint changes with the inputs.
	fp1, err := rd.fingerprint(1)
	require.NoError(t, err)
	rd.Vars = map[string]any{"pass": "rotated"}
	fp2, err := rd.fingerprint(1)
	require.NoError(t, err)
	require.NotEqual(t, fp1, fp2)
}

func TestResultsServer(t *testing.T) {
	obj := runnerSchema()
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	job := rt.job(res.Status.Runner.Job)
	id := runIdentityOf(job)
	dir := rt.mountInput(job)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := &SchemaRunResult{Version: runProtocolVersion, RunID: id.RunID, UID: res.UID, Requeue: true}

	t.Run("no client certificate", func(t *testing.T) {
		conn, err := grpc.NewClient(rt.addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: certPool(rt.pki.CAPEM()), ServerName: "localhost", MinVersion: tls.VersionTLS13,
		})))
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		err = conn.Invoke(ctx, resultsMethod, out, &reportResponse{}, grpc.CallContentSubtype("json"))
		require.Equal(t, codes.Unavailable, status.Code(err), "the TLS handshake fails: %v", err)
	})

	t.Run("certificate of another CA", func(t *testing.T) {
		other := newTestPKI(t)
		certPEM, keyPEM, err := other.runCertificate(id, time.Now().Add(time.Hour))
		require.NoError(t, err)
		forged := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(forged, runnerCertFile), certPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(forged, runnerKeyFile), keyPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(forged, runnerCAFile), rt.pki.CAPEM(), 0o600))
		sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		require.Error(t, ReportRunResult(sctx, forged, rt.addr, out))
	})

	t.Run("certificate of another run of the Job", func(t *testing.T) {
		certPEM, keyPEM, err := rt.pki.runCertificate(runIdentity{Namespace: id.Namespace, Job: id.Job, RunID: "0000000000"}, time.Now().Add(time.Hour))
		require.NoError(t, err)
		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, runnerCertFile), certPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(other, runnerKeyFile), keyPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(other, runnerCAFile), rt.pki.CAPEM(), 0o600))
		o := *out
		o.RunID = "0000000000"
		err = ReportRunResult(ctx, other, rt.addr, &o)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	// The run reports its result once: a later report does not replace it.
	require.NoError(t, ReportRunResult(ctx, dir, rt.addr, out))
	again := *out
	again.Requeue = false
	require.NoError(t, ReportRunResult(ctx, dir, rt.addr, &again))
	stored, err := readStoredResult(ctx, rt.c, job)
	require.NoError(t, err)
	require.True(t, stored.Requeue)

	// The certificate names the run, and expires after the deadline of the Job.
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, runnerCertFile), filepath.Join(dir, runnerKeyFile))
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	got, err := parseRunIdentity(cert)
	require.NoError(t, err)
	require.Equal(t, id, got)
	require.WithinDuration(t, time.Now().Add(time.Duration(runnerDeadline)*time.Second+15*time.Minute), cert.NotAfter, time.Minute)
}

func TestLoadOrCreateRunnerPKI(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	key := types.NamespacedName{Namespace: "atlas-operator", Name: "runner-ca"}
	p1, err := LoadOrCreateRunnerPKI(context.Background(), c, key)
	require.NoError(t, err)
	p2, err := LoadOrCreateRunnerPKI(context.Background(), c, key)
	require.NoError(t, err)
	require.Equal(t, p1.CAPEM(), p2.CAPEM(), "replicas share the CA")
}

func TestRunSchema_InvalidInput(t *testing.T) {
	out := RunSchema(context.Background(), &SchemaRunInput{Version: 99, RunID: "abc"}, nil)
	require.Equal(t, "unsupported run protocol version 99", out.Error)
	out = RunSchema(context.Background(), &SchemaRunInput{Version: runProtocolVersion, RunID: "abc"}, nil)
	require.Equal(t, "invalid run input: missing resource or data", out.Error)
}

// reconcilingSchema returns a resource past its first reconcile.
func reconcilingSchema() *dbv1alpha1.AtlasSchema {
	obj := runnerSchema()
	obj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling"}}
	return obj
}

func TestSchemaRunner_InputsChangeDuringRun(t *testing.T) {
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	first := res.Status.Runner.Job
	// The desired schema changes while the run is in progress.
	res.Spec.Schema.SQL = "CREATE TABLE foo (id INT PRIMARY KEY, c1 INT NULL);"
	require.NoError(t, rt.c.Update(context.Background(), res))
	result, res := rt.reconcile()
	require.Equal(t, ctrl.Result{}, result)
	require.Equal(t, first, res.Status.Runner.Job, "the run in progress is not replaced")
	// The run ends: its result is applied, and the resource is checked again shortly.
	require.NoError(t, rt.complete(first, nil))
	result, res = rt.reconcile()
	require.True(t, res.IsReady())
	require.Equal(t, recheckDelay, result.RequeueAfter)
	// The check starts the next run, for the new inputs.
	_, res = rt.reconcile()
	require.Len(t, rt.jobs(), 2)
	require.NotEqual(t, first, res.Status.Runner.Job)
	require.Equal(t, dbv1alpha1.ReasonReconciling, readyCondition(t, res).Reason)
}

func TestSchemaRunner_RunNotStartedIsRetried(t *testing.T) {
	ctx := context.Background()
	obj := reconcilingSchema()
	obj.Spec.Runner = &dbv1alpha1.RunnerSpec{ServiceAccountName: "atlas", ResyncInterval: &metav1.Duration{Duration: time.Hour}}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "atlas", Namespace: "test", Labels: map[string]string{
		dbv1alpha1.LabelRunnerAllowed: dbv1alpha1.RunnerAllowedValue,
	}}}
	rt := newRunnerTest(t, obj, sa)
	_, res := rt.reconcile()
	require.NoError(t, rt.complete(res.Status.Runner.Job, nil))
	rt.reconcile()
	require.True(t, rt.get().IsReady())

	// The resync is due, but the ServiceAccount is no longer allowed.
	sa.Labels = nil
	require.NoError(t, rt.c.Update(ctx, sa))
	res = rt.get()
	res.Status.Runner.LastRunTime = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
	require.NoError(t, rt.c.Status().Update(ctx, res))
	result, res := rt.reconcile()
	require.Equal(t, dbv1alpha1.ReasonRunnerServiceAccountNotAllowed, readyCondition(t, res).Reason)
	require.Equal(t, maxPendingDuration, result.RequeueAfter)
	require.NotNil(t, res.Status.Runner.RetryAt, "a run that did not start is retried")
	// The resource is not ready, so the resync alone would never start a run again.
	result, _ = rt.reconcile()
	require.Positive(t, result.RequeueAfter)
	require.Len(t, rt.jobs(), 1)

	// Allowed again: the retry starts the run.
	sa.Labels = map[string]string{dbv1alpha1.LabelRunnerAllowed: dbv1alpha1.RunnerAllowedValue}
	require.NoError(t, rt.c.Update(ctx, sa))
	res = rt.get()
	res.Status.Runner.RetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	require.NoError(t, rt.c.Status().Update(ctx, res))
	_, res = rt.reconcile()
	require.Len(t, rt.jobs(), 2)
	require.NotEmpty(t, res.Status.Runner.Job)
}

// flakyReader fails the first Secret reads with a transient error.
type flakyReader struct {
	client.Reader
	failSecrets int
}

func (f *flakyReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok && f.failSecrets > 0 {
		f.failSecrets--
		return apierrors.NewServiceUnavailable("etcd is unavailable")
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

func TestSchemaRunner_TransientResultReadError(t *testing.T) {
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	name := res.Status.Runner.Job
	require.NoError(t, rt.complete(name, nil))
	rt.r.apiReader = &flakyReader{Reader: rt.c, failSecrets: 1}
	_, err := rt.r.Reconcile(context.Background(), request(rt.obj))
	require.Error(t, err)
	res = rt.get()
	require.Equal(t, name, res.Status.Runner.Job, "the result of the same run is read again")
	require.Zero(t, res.Status.Failed)
	_, res = rt.reconcile()
	require.True(t, res.IsReady())
	require.Len(t, rt.jobs(), 1)
}

func TestSchemaRunner_LongName(t *testing.T) {
	// Cut at 63 characters, this name ends with "-", which a label value cannot.
	name := strings.Repeat("a", 62) + "-" + strings.Repeat("b", 10)
	for _, n := range []string{name, "short", strings.Repeat("x.", 40) + "x"} {
		require.Empty(t, validation.IsValidLabelValue(runOwnerLabel(n)), n)
	}
	require.Equal(t, "short", runOwnerLabel("short"))
	require.NotEqual(t, runOwnerLabel(name), runOwnerLabel(name+"c"))

	obj := reconcilingSchema()
	obj.Name = name
	rt := newRunnerTest(t, obj)
	_, res := rt.reconcile()
	require.Len(t, rt.jobs(), 1)
	job := rt.jobs()[0]
	require.Empty(t, validation.IsValidLabelValue(job.Labels[labelRunOwner]))
	require.Empty(t, validation.IsValidLabelValue(job.Spec.Template.Labels[labelRunOwner]))

	// The status update that recorded the run was lost: the run is adopted.
	stale := metav1.NewTime(time.Now().Add(-24 * time.Hour))
	retry := metav1.NewTime(time.Now().Add(-time.Hour))
	res.Status.Runner = &dbv1alpha1.RunnerStatus{LastRunTime: &stale, RetryAt: &retry}
	require.NoError(t, rt.c.Status().Update(context.Background(), res))
	_, res = rt.reconcile()
	require.Equal(t, job.Name, res.Status.Runner.Job)
	require.Equal(t, job.Annotations[annoFingerprint], res.Status.Runner.Fingerprint)
	require.NotNil(t, res.Status.Runner.LastRunTime)
	require.True(t, res.Status.Runner.LastRunTime.After(stale.Time), "the adopted run sets the time of the last run")
	require.Nil(t, res.Status.Runner.RetryAt)
	require.Len(t, rt.jobs(), 1)
}

func TestSchemaRunner_CollectsWhenInputsUnreadable(t *testing.T) {
	creds := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "db-creds", Namespace: "test"},
		Data:       map[string][]byte{"url": []byte("sqlite://file?mode=memory")},
	}
	obj := reconcilingSchema()
	obj.Spec.URL = ""
	obj.Spec.URLFrom = dbv1alpha1.Secret{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}, Key: "url",
	}}
	rt := newRunnerTest(t, obj, creds)
	_, res := rt.reconcile()
	name := res.Status.Runner.Job
	// The Secret of the database URL is deleted while the run is in progress.
	require.NoError(t, rt.c.Delete(context.Background(), creds))
	require.NoError(t, rt.complete(name, nil))
	_, res = rt.reconcile()
	require.True(t, res.IsReady(), "the run is collected without reading the inputs")
	require.Empty(t, res.Status.Runner.Job)
	// The next reconcile reports the unreadable inputs.
	_, res = rt.reconcile()
	require.Equal(t, "ReadSchema", readyCondition(t, res).Reason)
}

// jobCacheMiss is a client whose cache has not seen any Job yet.
type jobCacheMiss struct{ client.Client }

func (c jobCacheMiss) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestSchemaRunner_JobNotInCacheYet(t *testing.T) {
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	name := res.Status.Runner.Job
	rt.r.Client = jobCacheMiss{Client: rt.c}
	result, res := rt.reconcile()
	require.Equal(t, ctrl.Result{}, result)
	require.Equal(t, name, res.Status.Runner.Job)
	require.Zero(t, res.Status.Failed)
	require.Equal(t, dbv1alpha1.ReasonReconciling, readyCondition(t, res).Reason)
}

func TestSchemaRunner_WaitsForStoppingRunner(t *testing.T) {
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	job := rt.job(res.Status.Runner.Job)
	// The Job failed at its deadline, while its runner is still reporting.
	rt.finish(job, &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, batchv1.JobFailed, time.Now())
	result, res := rt.reconcile()
	require.Equal(t, ctrl.Result{RequeueAfter: retryDuration}, result)
	require.Equal(t, job.Name, res.Status.Runner.Job)
	require.NoError(t, rt.report(job.Name, nil))
	_, res = rt.reconcile()
	require.True(t, res.IsReady())
}

func TestSchemaRunner_StoppingRunnerGivesUp(t *testing.T) {
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	job := rt.job(res.Status.Runner.Job)
	// The runner did not stop within its grace period.
	at := time.Now().Add(-time.Duration(runnerGracePeriod+1) * time.Second)
	rt.finish(job, &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, batchv1.JobFailed, at)
	_, res = rt.reconcile()
	require.Equal(t, dbv1alpha1.ReasonRunnerFailed, readyCondition(t, res).Reason)
	require.Contains(t, readyCondition(t, res).Message, "the runner reported no result")
	require.Empty(t, res.Status.Runner.Job)
}

func TestRunSchema_BoundedMessages(t *testing.T) {
	big := strings.Repeat("x", 100<<10)
	mock := &mockAtlasExec{schemaInspect: mockCmd[string]{err: errors.New(big)}}
	rd, err := newRunData(&managedData{
		EnvName: defaultEnvName,
		URL:     must(url.Parse("sqlite://file?mode=memory")),
		DevURL:  "sqlite://dev?mode=memory",
		Desired: &url.URL{Scheme: dbv1alpha1.SchemaTypeFile, Path: "schema.sql"},
		schema:  []byte("CREATE TABLE foo (id INT PRIMARY KEY);"),
	})
	require.NoError(t, err)
	out := RunSchema(context.Background(), &SchemaRunInput{
		Version: runProtocolVersion, RunID: "abc", Resource: reconcilingSchema(), Data: rd,
	}, func(string, *Cloud) (AtlasExec, error) { return mock, nil })
	require.Empty(t, out.Error)
	c := apimeta.FindStatusCondition(out.Status.Conditions, "Ready")
	require.NotNil(t, c)
	require.Equal(t, "CalculatingHash", c.Reason)
	for _, c := range out.Status.Conditions {
		require.LessOrEqual(t, len(c.Message), maxRunMessage)
	}
	require.NotEmpty(t, out.Events)
	for _, e := range out.Events {
		require.LessOrEqual(t, len(e.Message), maxEventMessage)
	}
}

func TestResultsServer_RejectsLargeResult(t *testing.T) {
	ctx := context.Background()
	rt := newRunnerTest(t, reconcilingSchema())
	_, res := rt.reconcile()
	job := rt.job(res.Status.Runner.Job)
	id := runIdentityOf(job)
	srv := NewResultsServer("", nil, rt.c, rt.c, rt.r.scheme)
	out := &SchemaRunResult{Version: runProtocolVersion, RunID: id.RunID, UID: res.UID, Error: strings.Repeat("<", maxStoredResult)}
	err := srv.report(ctx, id, out)
	require.Equal(t, codes.InvalidArgument, status.Code(err), "retrying cannot store it: %v", err)
	_, err = readStoredResult(ctx, rt.c, job)
	require.EqualError(t, err, "the runner reported no result")
}

func TestServerCert_Renewal(t *testing.T) {
	sc := &serverCert{pki: newTestPKI(t), hosts: []string{"localhost"}}
	c1, err := sc.get(nil)
	require.NoError(t, err)
	c2, err := sc.get(nil)
	require.NoError(t, err)
	require.Same(t, c1, c2)
	leaf, err := x509.ParseCertificate(c1.Certificate[0])
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(serverCertValidity), leaf.NotAfter, time.Minute)
	// Halfway through its validity, the certificate is renewed.
	sc.renewAt = time.Now().Add(-time.Second)
	c3, err := sc.get(nil)
	require.NoError(t, err)
	require.NotSame(t, c1, c3)
	renewed, err := x509.ParseCertificate(c3.Certificate[0])
	require.NoError(t, err)
	require.NotEqual(t, leaf.SerialNumber, renewed.SerialNumber)
}

func TestNextRun_MinResyncInterval(t *testing.T) {
	last := metav1.Now()
	res := reconcilingSchema()
	res.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Applied"}}
	res.Spec.Runner = &dbv1alpha1.RunnerSpec{ResyncInterval: &metav1.Duration{Duration: time.Second}}
	res.Status.Runner = &dbv1alpha1.RunnerStatus{LastRunTime: &last}
	next, ok := nextRun(res)
	require.True(t, ok)
	require.Equal(t, last.Add(minResyncInterval), next)
}
