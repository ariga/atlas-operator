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
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	dbv1alpha1 "github.com/ariga/atlas-operator/api/v1alpha1"
)

//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=create;delete;get;list;watch
//+kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=get

const (
	// runnerContainer is the name of the container that runs the Atlas CLI.
	runnerContainer = "runner"
	// runnerCommand is the entrypoint of the runner image.
	runnerCommand = "/atlas-runner"
	// runnerInputDir is where the input Secret of a run is mounted.
	runnerInputDir = "/atlas/input"
	// runnerInputFile is the key of the run input in the input Secret.
	runnerInputFile = "run.json"
	// runnerHomeDir is the HOME of the Atlas CLI in the runner pod.
	runnerHomeDir = "/home/atlas"
	// runnerUser is the user and group the runner pod runs as.
	runnerUser = 65532
	// runnerDeadline is the default duration limit of a run.
	runnerDeadline = int64(3600)
	// runnerTTL is how long a finished Job is kept, to read its result and debug it.
	runnerTTL = int32(600)
	// labelRunID identifies the Job, Secret and pod of a run.
	labelRunID = "atlasgo.io/run-id"
	// labelRunOwner is the name of the resource a run belongs to.
	labelRunOwner = "atlasgo.io/atlasschema"
	// annoFingerprint is the fingerprint of the inputs of a run.
	annoFingerprint = "atlasgo.io/fingerprint"
	// maxRunEvents limits the events a run reports.
	maxRunEvents = 20
	// maxRunMessage limits the length of a condition message a run reports.
	maxRunMessage = 16 << 10
	// maxEventMessage limits the length of an event message a run reports.
	maxEventMessage = 4 << 10
	// RunnerReportTimeout bounds how long a runner tries to report its result.
	RunnerReportTimeout = 2 * time.Minute
	// runnerGracePeriod lets a runner stopped at its deadline report its result.
	runnerGracePeriod = int64(RunnerReportTimeout/time.Second) + 30
	// minResyncInterval is the shortest resync interval, as each resync is a pod.
	minResyncInterval = time.Minute
	// recheckDelay is when a resource is reconciled again after a run ends, to
	// start the next run if its inputs changed while the run was in progress.
	recheckDelay = 2 * time.Second
)

// errRunnerStopping is returned while the runner of a finished Job may still
// report its result.
var errRunnerStopping = errors.New("waiting for the runner to stop")

type (
	// RunnerOptions configures the runner pods of pod execution mode.
	RunnerOptions struct {
		// Image is the image of the runner pod. It contains the Atlas CLI and the
		// runner entrypoint.
		Image string
		// ImagePullPolicy is the pull policy of the runner image.
		ImagePullPolicy corev1.PullPolicy
		// ResultsAddress is the host:port of the results endpoint of the operator,
		// as runner pods reach it.
		ResultsAddress string
		// PKI issues the client certificates runner pods report their results with.
		PKI *RunnerPKI
	}
	// SchemaRunInput is everything a runner pod needs to run the Atlas CLI for an
	// AtlasSchema. The controller writes it to the input Secret of the run.
	SchemaRunInput struct {
		// Version is the version of the run protocol.
		Version int `json:"version"`
		// RunID identifies the run.
		RunID string `json:"runID"`
		// Resource is the resource as it was when the run started.
		Resource *dbv1alpha1.AtlasSchema `json:"resource"`
		// Data is the managed database and its desired state.
		Data *runData `json:"data"`
		// CleanDevDB cleans the dev database before using it.
		CleanDevDB bool `json:"cleanDevDB,omitempty"`
		// ResultsAddress is where the runner reports the result of the run.
		ResultsAddress string `json:"resultsAddress"`
	}
	// SchemaRunResult is the outcome of a run, written by the runner pod to its log.
	SchemaRunResult struct {
		// Version is the version of the run protocol.
		Version int `json:"version"`
		// RunID identifies the run.
		RunID string `json:"runID"`
		// UID is the UID of the resource of the run.
		UID types.UID `json:"uid"`
		// Status is the status of the resource after the run.
		Status dbv1alpha1.AtlasSchemaStatus `json:"status"`
		// RequeueAfter asks for another run after this duration.
		RequeueAfter time.Duration `json:"requeueAfter,omitempty"`
		// Requeue asks for another run.
		Requeue bool `json:"requeue,omitempty"`
		// Events are the events the run reported on the resource.
		Events []RunEvent `json:"events,omitempty"`
		// Error is set when the runner could not run, for example on invalid input.
		Error string `json:"error,omitempty"`
	}
	// RunEvent is an event a run reports on its resource.
	RunEvent struct {
		Type    string `json:"type"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	// runData is the serialized form of managedData.
	runData struct {
		EnvName string                     `json:"envName"`
		URL     string                     `json:"url,omitempty"`
		DevURL  string                     `json:"devURL,omitempty"`
		Schemas []string                   `json:"schemas,omitempty"`
		Exclude []string                   `json:"exclude,omitempty"`
		Policy  *dbv1alpha1.Policy         `json:"policy,omitempty"`
		TxMode  dbv1alpha1.TransactionMode `json:"txMode,omitempty"`
		Desired *runURL                    `json:"desired,omitempty"`
		Cloud   *Cloud                     `json:"cloud,omitempty"`
		Config  string                     `json:"config,omitempty"`
		Vars    map[string]any             `json:"vars,omitempty"`
		Schema  []byte                     `json:"schema,omitempty"`
	}
	// runURL is the serialized form of the desired state URL. A file URL has no
	// host, so it does not survive url.URL.String and url.Parse.
	runURL struct {
		Scheme   string `json:"scheme"`
		Host     string `json:"host,omitempty"`
		Path     string `json:"path,omitempty"`
		RawQuery string `json:"rawQuery,omitempty"`
	}
)

// runProtocolVersion is the version of SchemaRunInput and SchemaRunResult.
const runProtocolVersion = 1

// UseRunnerPods makes the controller run the Atlas CLI in a runner pod, in the
// namespace of each resource, instead of in the controller process.
func (r *AtlasSchemaReconciler) UseRunnerPods(o RunnerOptions) {
	r.runner = &o
}

// newRunData returns the serialized form of the given data.
func newRunData(d *managedData) (*runData, error) {
	rd := &runData{
		EnvName: d.EnvName,
		DevURL:  d.DevURL,
		Schemas: d.Schemas,
		Exclude: d.Exclude,
		Policy:  d.Policy.DeepCopy(),
		TxMode:  d.TxMode,
		Cloud:   d.Cloud,
		Vars:    d.Vars,
		Schema:  d.schema,
	}
	if d.URL != nil {
		rd.URL = d.URL.String()
	}
	if u := d.Desired; u != nil {
		if u.Opaque != "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("unsupported desired state URL %q", u.Redacted())
		}
		rd.Desired = &runURL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}
	}
	if d.Config != nil {
		rd.Config = string(d.Config.Bytes())
	}
	return rd, nil
}

// managedData returns the managed data the run data was created from.
func (rd *runData) managedData() (*managedData, error) {
	d := &managedData{
		EnvName: rd.EnvName,
		DevURL:  rd.DevURL,
		Schemas: rd.Schemas,
		Exclude: rd.Exclude,
		Policy:  rd.Policy,
		TxMode:  rd.TxMode,
		Cloud:   rd.Cloud,
		Vars:    make(map[string]any, len(rd.Vars)),
		schema:  rd.Schema,
	}
	if rd.URL != "" {
		u, err := url.Parse(rd.URL)
		if err != nil {
			// Not the parse error, as it contains the URL and its credentials.
			return nil, errors.New("invalid database URL")
		}
		d.URL = u
	}
	if u := rd.Desired; u != nil {
		d.Desired = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}
	}
	if rd.Config != "" {
		f, diags := hclwrite.ParseConfig([]byte(rd.Config), "", hcl.InitialPos)
		if diags.HasErrors() {
			return nil, fmt.Errorf("failed to parse project configuration: %v", diags)
		}
		d.Config = f
	}
	// JSON decodes a list of values as []any, which atlasexec renders as one
	// --var flag per element, like the []string it was encoded from.
	for k, v := range rd.Vars {
		switch v := v.(type) {
		case string:
			d.Vars[k] = v
		case []any:
			l := make([]string, 0, len(v))
			for _, e := range v {
				s, ok := e.(string)
				if !ok {
					return nil, fmt.Errorf("invalid value of variable %q", k)
				}
				l = append(l, s)
			}
			d.Vars[k] = l
		default:
			return nil, fmt.Errorf("invalid value of variable %q", k)
		}
	}
	return d, nil
}

// fingerprint identifies the inputs of a run: a new run starts when they change.
func (rd *runData) fingerprint(generation int64) (string, error) {
	b, err := json.Marshal(struct {
		Generation int64    `json:"generation"`
		Data       *runData `json:"data"`
	}{generation, rd})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16]), nil
}

// RunSchema runs the Atlas CLI for the given input, the way the controller does
// in-process, and returns the result. It is the entrypoint of the runner pod.
func RunSchema(ctx context.Context, in *SchemaRunInput, newCLI func(dir string, c *Cloud) (AtlasExec, error)) *SchemaRunResult {
	out := &SchemaRunResult{Version: runProtocolVersion, RunID: in.RunID}
	switch {
	case in.Version != runProtocolVersion:
		out.Error = fmt.Sprintf("unsupported run protocol version %d", in.Version)
		return out
	case in.Resource == nil || in.Data == nil:
		out.Error = "invalid run input: missing resource or data"
		return out
	}
	out.UID = in.Resource.UID
	data, err := in.Data.managedData()
	if err != nil {
		out.Error = err.Error()
		return out
	}
	res := in.Resource.DeepCopy()
	e := &schemaExec{
		newCLI: newCLI,
		event: func(eventtype, reason, msg string) {
			if len(out.Events) < maxRunEvents {
				out.Events = append(out.Events, RunEvent{Type: eventtype, Reason: reason, Message: truncate(msg, maxEventMessage)})
			}
		},
		// The controller computes the delay of a plan waiting for approval, as it
		// keeps track of the plans across runs.
		pendingDelay: func(string) time.Duration { return retryDuration },
		cleanDevDB:   in.CleanDevDB,
		// The controller marked the resource as reconciling when it started the run.
		markReconciling: false,
	}
	r, err := e.run(ctx, res, data)
	if err != nil {
		// run reports errors in the status, and requeues the transient ones.
		out.Error = err.Error()
	}
	out.Status = res.Status
	out.Status.Runner = nil
	// Keep the result small enough to be stored. The controller truncates the
	// messages it applies to the same length.
	for i := range out.Status.Conditions {
		out.Status.Conditions[i].Message = truncate(out.Status.Conditions[i].Message, maxRunMessage)
	}
	out.Error = truncate(out.Error, maxRunMessage)
	out.Requeue, out.RequeueAfter = r.Requeue, r.RequeueAfter //nolint:staticcheck
	return out
}

// reconcileWithRunner reconciles the resource by running the Atlas CLI in a
// runner pod. It starts a new run when the inputs changed, the last run asked to
// run again, or the resync interval elapsed. The run in progress is collected by
// collectRun, before the inputs are read.
func (r *AtlasSchemaReconciler) reconcileWithRunner(ctx context.Context, res *dbv1alpha1.AtlasSchema, data *managedData) (ctrl.Result, error) {
	// The fingerprint is computed before the dev database is set up, so checking
	// whether a run is needed does not spin up a dev database.
	rd, err := newRunData(data)
	if err != nil {
		return r.resultErr(res, err, "ReadSchema")
	}
	fp, err := rd.fingerprint(res.Generation)
	if err != nil {
		return r.resultErr(res, err, "ReadSchema")
	}
	if res.Status.Runner == nil {
		res.Status.Runner = &dbv1alpha1.RunnerStatus{}
	}
	st := res.Status.Runner
	if st.Job != "" {
		return r.collectRun(ctx, res)
	}
	// Adopt a run whose start was not recorded, for example because the status
	// update failed, so two runs never apply to the same database at once.
	switch job, err := r.activeRunJob(ctx, res); {
	case err != nil:
		return r.resultErr(res, err, dbv1alpha1.ReasonCreatingRunner)
	case job != nil:
		started := job.CreationTimestamp
		if started.IsZero() {
			started = metav1.Now()
		}
		st.Job, st.Fingerprint, st.LastRunTime, st.RetryAt = job.Name, job.Annotations[annoFingerprint], &started, nil
		return ctrl.Result{}, nil
	}
	if st.Fingerprint == fp {
		next, ok := nextRun(res)
		if !ok {
			// The last run is up to date, or failed in a way retrying cannot fix.
			return ctrl.Result{}, nil
		}
		if d := time.Until(next); d > 0 {
			return ctrl.Result{RequeueAfter: d}, nil
		}
	}
	result, err := r.startRun(ctx, res, data, rd, fp)
	if st.Job == "" && err == nil && result.RequeueAfter > 0 {
		// The run did not start. Try again even if the inputs do not change, for
		// example on a resync, which only starts on a ready resource.
		t := metav1.NewTime(time.Now().Add(result.RequeueAfter))
		st.RetryAt = &t
	}
	return result, err
}

// nextRun returns when the next run of a resource whose inputs did not change
// starts, if any.
func nextRun(res *dbv1alpha1.AtlasSchema) (time.Time, bool) {
	st := res.Status.Runner
	switch rs := res.Spec.Runner; {
	case st.RetryAt != nil:
		return st.RetryAt.Time, true
	case rs != nil && rs.ResyncInterval != nil && rs.ResyncInterval.Duration > 0 && res.IsReady() && st.LastRunTime != nil:
		return st.LastRunTime.Add(max(rs.ResyncInterval.Duration, minResyncInterval)), true
	default:
		return time.Time{}, false
	}
}

// startRun starts a new run of the resource.
func (r *AtlasSchemaReconciler) startRun(ctx context.Context, res *dbv1alpha1.AtlasSchema, data *managedData, rd *runData, fp string) (ctrl.Result, error) {
	st := res.Status.Runner
	switch err := r.checkRunnerServiceAccount(ctx, res); {
	case isTransient(err):
		return r.resultErr(res, err, dbv1alpha1.ReasonCreatingRunner)
	case err != nil:
		// The label may be added later, without any change to the resource.
		res.SetNotReady(dbv1alpha1.ReasonRunnerServiceAccountNotAllowed, err.Error())
		r.recorder.Event(res, corev1.EventTypeWarning, dbv1alpha1.ReasonRunnerServiceAccountNotAllowed, err.Error())
		return ctrl.Result{RequeueAfter: maxPendingDuration}, nil
	}
	devDBManaged, err := r.setupDevDB(ctx, res, data)
	if err != nil {
		return r.resultPending(res, dbv1alpha1.ReasonGettingDevDB, err.Error())
	}
	id, err := newRunID()
	if err != nil {
		return r.resultErr(res, err, dbv1alpha1.ReasonCreatingRunner)
	}
	// The run sees the resource as it was before this reconcile changed it.
	snapshot := res.DeepCopy()
	snapshot.ManagedFields = nil
	snapshot.Annotations = nil
	snapshot.Status.Runner = nil
	in := rd
	in.DevURL = data.DevURL
	input, err := json.Marshal(&SchemaRunInput{
		Version:        runProtocolVersion,
		RunID:          id,
		Resource:       snapshot,
		Data:           in,
		CleanDevDB:     shouldCleanDevDB(data.DevURL, devDBManaged, res.Spec.DevDB, configHasDev(data.Config, data.EnvName), res.Generation, res.Status.Failed),
		ResultsAddress: r.runner.ResultsAddress,
	})
	if err != nil {
		return r.resultErr(res, err, dbv1alpha1.ReasonCreatingRunner)
	}
	job, err := r.createRun(ctx, res, id, fp, input)
	if err != nil {
		return r.resultErr(res, err, dbv1alpha1.ReasonCreatingRunner)
	}
	log.FromContext(ctx).Info("started a run of the Atlas CLI", "job", job.Name)
	if st.Fingerprint != fp {
		// New inputs: the last result no longer describes the resource. Retries and
		// resyncs keep it, so a ready resource stays ready while it is checked.
		res.SetReconciling(fmt.Sprintf("Running the Atlas CLI in Job %s", job.Name))
	}
	now := metav1.Now()
	st.Job, st.Fingerprint, st.LastRunTime, st.RetryAt = job.Name, fp, &now, nil
	return ctrl.Result{}, nil
}

// collectRun reads the result of the run in progress, once its Job is finished,
// and applies it to the resource.
func (r *AtlasSchemaReconciler) collectRun(ctx context.Context, res *dbv1alpha1.AtlasSchema) (ctrl.Result, error) {
	st := res.Status.Runner
	job, err := r.runJob(ctx, res.Namespace, st.Job)
	switch {
	case apierrors.IsNotFound(err):
		name := st.Job
		st.Job = ""
		return r.finishRun(res, must2(r.resultErr(res, fmt.Errorf("the Job %s of the run was deleted before it reported a result", name), dbv1alpha1.ReasonRunnerFailed)))
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(job, res):
		st.Job = ""
		return r.finishRun(res, must2(r.resultErr(res, fmt.Errorf("the Job %s is not owned by the resource", job.Name), dbv1alpha1.ReasonRunnerFailed)))
	case !jobFinished(job):
		// The controller is notified when the Job it owns finishes.
		return ctrl.Result{}, nil
	}
	out, err := r.readRunResult(ctx, res, job)
	switch {
	case errors.Is(err, errRunnerStopping):
		return ctrl.Result{RequeueAfter: retryDuration}, nil
	case isTransient(err):
		// Read the result of the same run again.
		return ctrl.Result{}, err
	}
	st.Job = ""
	if err != nil {
		return r.finishRun(res, must2(r.resultErr(res, fmt.Errorf("run %s: %w", job.Name, err), dbv1alpha1.ReasonRunnerFailed)))
	}
	for _, e := range out.Events {
		if (e.Type == corev1.EventTypeNormal || e.Type == corev1.EventTypeWarning) && len(e.Reason) <= 128 && validReason(e.Reason) {
			r.recorder.Event(res, e.Type, e.Reason, truncate(e.Message, maxEventMessage))
		}
	}
	if err := applyRunStatus(res, &out.Status); err != nil {
		return r.finishRun(res, must2(r.resultErr(res, fmt.Errorf("run %s reported an invalid status: %w", job.Name, err), dbv1alpha1.ReasonRunnerFailed)))
	}
	return r.finishRun(res, ctrl.Result{Requeue: out.Requeue, RequeueAfter: out.RequeueAfter}) //nolint:staticcheck
}

// runJob returns the Job of the run in progress. A Job created moments ago may
// not be in the cache yet, so a Job missing from it is read from the API server.
func (r *AtlasSchemaReconciler) runJob(ctx context.Context, ns, name string) (*batchv1.Job, error) {
	key, job := types.NamespacedName{Namespace: ns, Name: name}, &batchv1.Job{}
	err := r.Get(ctx, key, job)
	if apierrors.IsNotFound(err) {
		err = r.apiReader.Get(ctx, key, job)
	}
	return job, err
}

// must2 drops the error of a result function that never returns one.
func must2(r ctrl.Result, _ error) ctrl.Result { return r }

// finishRun records when the resource runs again after the run that just ended.
// The resource is reconciled again shortly: its status update does not trigger a
// reconcile, and its inputs may have changed while the run was in progress.
func (r *AtlasSchemaReconciler) finishRun(res *dbv1alpha1.AtlasSchema, result ctrl.Result) (ctrl.Result, error) {
	st, now := res.Status.Runner, time.Now()
	d := result.RequeueAfter
	if d == 0 && result.Requeue { //nolint:staticcheck
		d = retryDuration
	}
	if c := meta.FindStatusCondition(res.Status.Conditions, "Ready"); c != nil && c.Reason == dbv1alpha1.ReasonApprovalPending && d > 0 {
		// Back off checking the plan, as each check is a new pod.
		d = r.pending.delay(client.ObjectKeyFromObject(res), res.Status.PlanURL, now)
	}
	st.RetryAt = nil
	if d > 0 {
		t := metav1.NewTime(now.Add(d))
		st.RetryAt = &t
	}
	return ctrl.Result{RequeueAfter: recheckDelay}, nil
}

// checkRunnerServiceAccount returns an error if the runner pod of the resource
// may not run as the ServiceAccount it names. A namespace admin opts a
// ServiceAccount in with a label, so the ServiceAccounts a resource may use are
// chosen by whoever manages the namespace, not by whoever edits the resource.
func (r *AtlasSchemaReconciler) checkRunnerServiceAccount(ctx context.Context, res *dbv1alpha1.AtlasSchema) error {
	name := ""
	if rs := res.Spec.Runner; rs != nil {
		name = rs.ServiceAccountName
	}
	if name == "" {
		// The default ServiceAccount, with no token mounted by default.
		return nil
	}
	sa := &corev1.ServiceAccount{}
	switch err := r.apiReader.Get(ctx, types.NamespacedName{Namespace: res.Namespace, Name: name}, sa); {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("the runner ServiceAccount %q is not found", name)
	case err != nil:
		return transient(err)
	case sa.Labels[dbv1alpha1.LabelRunnerAllowed] != dbv1alpha1.RunnerAllowedValue:
		return fmt.Errorf("the runner ServiceAccount %q must have the label %s=%s to be used by the operator",
			name, dbv1alpha1.LabelRunnerAllowed, dbv1alpha1.RunnerAllowedValue)
	}
	return nil
}

// activeRunJob returns the unfinished Job of a run of the resource, if any.
func (r *AtlasSchemaReconciler) activeRunJob(ctx context.Context, res *dbv1alpha1.AtlasSchema) (*batchv1.Job, error) {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(res.Namespace), client.MatchingLabels{labelRunOwner: runOwnerLabel(res.Name)}); err != nil {
		return nil, transient(err)
	}
	for i := range jobs.Items {
		if j := &jobs.Items[i]; metav1.IsControlledBy(j, res) && !jobFinished(j) {
			return j, nil
		}
	}
	return nil, nil
}

// createRun creates the Job of a run and the Secret holding its input.
func (r *AtlasSchemaReconciler) createRun(ctx context.Context, res *dbv1alpha1.AtlasSchema, id, fp string, input []byte) (*batchv1.Job, error) {
	job := r.runnerJob(res, id, fp)
	if err := controllerutil.SetControllerReference(res, job, r.scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil {
		return nil, transient(err)
	}
	// The run reports its result with a certificate of its own, valid until
	// shortly after its deadline.
	deadline := time.Duration(*job.Spec.ActiveDeadlineSeconds) * time.Second
	certPEM, keyPEM, err := r.runner.PKI.runCertificate(runIdentityOf(job), time.Now().Add(deadline+15*time.Minute))
	if err != nil {
		r.deleteJob(ctx, job)
		return nil, err
	}
	// The Secret is owned by the Job, so it is deleted with it.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name,
			Namespace: job.Namespace,
			Labels:    runLabels(res, id),
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			runnerInputFile: input,
			runnerCertFile:  certPEM,
			runnerKeyFile:   keyPEM,
			runnerCAFile:    r.runner.PKI.CAPEM(),
		},
	}
	if err := controllerutil.SetOwnerReference(job, secret, r.scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, secret); err != nil {
		// The pod would wait for the Secret until the deadline of the Job.
		r.deleteJob(ctx, job)
		return nil, transient(err)
	}
	return job, nil
}

// deleteJob deletes the Job of a run that could not start.
func (r *AtlasSchemaReconciler) deleteJob(ctx context.Context, job *batchv1.Job) {
	if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		log.FromContext(ctx).Error(err, "unable to delete the Job of a run", "job", job.Name)
	}
}

// runnerJob returns the Job of a run.
func (r *AtlasSchemaReconciler) runnerJob(res *dbv1alpha1.AtlasSchema, id, fp string) *batchv1.Job {
	rs := res.Spec.Runner
	if rs == nil {
		rs = &dbv1alpha1.RunnerSpec{}
	}
	labels, annotations := map[string]string{}, map[string]string{}
	if m := rs.Metadata; m != nil {
		for k, v := range m.Labels {
			labels[k] = v
		}
		for k, v := range m.Annotations {
			annotations[k] = v
		}
	}
	for k, v := range runLabels(res, id) {
		labels[k] = v
	}
	home := corev1.Volume{Name: "home", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
	homeMount := corev1.VolumeMount{Name: "home", MountPath: runnerHomeDir}
	if c := rs.HomeVolumeClaim; c != "" {
		home.VolumeSource = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c}}
		// Each resource keeps its Atlas home in its own directory of the volume.
		homeMount.SubPath = "atlasschema/" + res.Name
	}
	container := corev1.Container{
		Name:            runnerContainer,
		Image:           r.runner.Image,
		ImagePullPolicy: r.runner.ImagePullPolicy,
		Command:         []string{runnerCommand},
		Args:            []string{"--input", runnerInputDir + "/" + runnerInputFile},
		Env: []corev1.EnvVar{
			{Name: "HOME", Value: runnerHomeDir},
			{Name: "TMPDIR", Value: "/tmp"},
			{Name: "ATLAS_KUBERNETES_OPERATOR", Value: "1"},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "input", MountPath: runnerInputDir, ReadOnly: true},
			{Name: "tmp", MountPath: "/tmp"},
			homeMount,
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	if rs.Resources != nil {
		container.Resources = *rs.Resources
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        runJobName(res.Name, id),
			Namespace:   res.Namespace,
			Labels:      runLabels(res, id),
			Annotations: map[string]string{annoFingerprint: fp},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(0)),
			ActiveDeadlineSeconds:   ptr.To(ptr.Deref(rs.ActiveDeadlineSeconds, runnerDeadline)),
			TTLSecondsAfterFinished: ptr.To(runnerTTL),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					// A runner stopped at its deadline still reports its result.
					TerminationGracePeriodSeconds: ptr.To(runnerGracePeriod),
					ServiceAccountName:            rs.ServiceAccountName,
					AutomountServiceAccountToken:  ptr.To(ptr.Deref(rs.AutomountServiceAccountToken, false)),
					EnableServiceLinks:            ptr.To(false),
					NodeSelector:                  rs.NodeSelector,
					Tolerations:                   rs.Tolerations,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To(int64(runnerUser)),
						RunAsGroup:     ptr.To(int64(runnerUser)),
						FSGroup:        ptr.To(int64(runnerUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{container},
					Volumes: []corev1.Volume{
						{Name: "input", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName:  runJobName(res.Name, id),
							DefaultMode: ptr.To(int32(0o440)),
						}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						home,
					},
				},
			},
		},
	}
}

// readRunResult reads the result the run of a finished Job reported.
func (r *AtlasSchemaReconciler) readRunResult(ctx context.Context, res *dbv1alpha1.AtlasSchema, job *batchv1.Job) (*SchemaRunResult, error) {
	out, err := readStoredResult(ctx, r.apiReader, job)
	switch {
	case isTransient(err):
		return nil, err
	case err != nil:
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{labelRunID: job.Labels[labelRunID]}); err != nil {
			return nil, transient(err)
		}
		// A Job fails at its deadline while its runner may still report the result.
		// Wait for the runner to stop, for as long as it is allowed to report.
		if c := jobFinishedCondition(job); c != nil && time.Since(c.LastTransitionTime.Time) < time.Duration(runnerGracePeriod)*time.Second {
			for i := range pods.Items {
				if p := &pods.Items[i]; metav1.IsControlledBy(p, job) && !runnerStopped(p) {
					return nil, errRunnerStopping
				}
			}
		}
		// Say why the runner ended without a result.
		msgs := []string{err.Error()}
		if c := jobCondition(job, batchv1.JobFailed); c != nil {
			msgs = append(msgs, fmt.Sprintf("the Job failed: %s: %s", c.Reason, c.Message))
		}
		for i := range pods.Items {
			if p := &pods.Items[i]; metav1.IsControlledBy(p, job) {
				if m := terminationMessage(p); m != "" {
					msgs = append(msgs, fmt.Sprintf("pod %s: %s", p.Name, m))
				}
			}
		}
		return nil, errors.New(strings.Join(msgs, "; "))
	case out.UID != res.UID:
		return nil, errors.New("the result belongs to another resource")
	case out.Error != "":
		return nil, fmt.Errorf("the runner failed: %s", truncate(out.Error, maxRunMessage))
	}
	return out, nil
}

// runnerStopped reports whether the runner container of the pod is stopped.
func runnerStopped(p *corev1.Pod) bool {
	switch p.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed, corev1.PodPending:
		// A pending runner never started, for example as its image could not be pulled.
		return true
	}
	for _, s := range p.Status.ContainerStatuses {
		if s.Name == runnerContainer {
			return s.State.Terminated != nil
		}
	}
	return true
}

// terminationMessage returns the termination state of the runner container.
func terminationMessage(p *corev1.Pod) string {
	for _, s := range p.Status.ContainerStatuses {
		if t := s.State.Terminated; s.Name == runnerContainer && t != nil {
			msg := fmt.Sprintf("exit code %d, %s", t.ExitCode, t.Reason)
			if t.Message != "" {
				msg += ": " + truncate(strings.TrimSpace(t.Message), 1024)
			}
			return msg
		}
	}
	return ""
}

// applyRunStatus applies the status reported by a run to the resource. The run
// is not trusted: only the fields a run sets are taken, and they are validated so
// that a run cannot break the status updates of its resource.
func applyRunStatus(res *dbv1alpha1.AtlasSchema, s *dbv1alpha1.AtlasSchemaStatus) error {
	if len(s.Conditions) > 8 {
		return errors.New("too many conditions")
	}
	for _, c := range s.Conditions {
		if err := validCondition(c); err != nil {
			return err
		}
	}
	if s.Failed < 0 || s.LastApplied < 0 || s.ObservedGeneration > res.Generation {
		return errors.New("invalid counters")
	}
	for _, c := range s.Conditions {
		c.Message = truncate(c.Message, maxRunMessage)
		meta.SetStatusCondition(&res.Status.Conditions, c)
	}
	res.Status.ObservedGeneration = s.ObservedGeneration
	res.Status.ObservedHash = truncate(s.ObservedHash, 256)
	res.Status.LastApplied = s.LastApplied
	res.Status.PlanURL = truncate(s.PlanURL, 2048)
	res.Status.PlanLink = truncate(s.PlanLink, 2048)
	res.Status.Failed = s.Failed
	return nil
}

// validCondition validates the fields of a condition reported by a run as the
// API server does, so the status update of the resource does not fail.
func validCondition(c metav1.Condition) error {
	switch {
	case !slices.Contains([]string{"Ready", "Reconciling", "Stalled"}, c.Type):
		return fmt.Errorf("unexpected condition type %q", truncate(c.Type, 64))
	case !slices.Contains([]metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown}, c.Status):
		return fmt.Errorf("invalid status of condition %q", c.Type)
	case len(c.Reason) == 0 || len(c.Reason) > 1024 || !validReason(c.Reason):
		return fmt.Errorf("invalid reason of condition %q", c.Type)
	}
	return nil
}

// validReason reports whether s matches ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$.
func validReason(s string) bool {
	for i, r := range s {
		alpha := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		switch {
		case i == 0 && !alpha:
			return false
		case alpha, r >= '0' && r <= '9', r == '_':
		case (r == ',' || r == ':') && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}

// jobFinished reports whether the Job is complete or failed.
func jobFinished(j *batchv1.Job) bool {
	return jobFinishedCondition(j) != nil
}

// jobFinishedCondition returns the condition that marks the Job as complete or
// failed, if any.
func jobFinishedCondition(j *batchv1.Job) *batchv1.JobCondition {
	if c := jobCondition(j, batchv1.JobComplete); c != nil {
		return c
	}
	return jobCondition(j, batchv1.JobFailed)
}

// jobCondition returns the condition of the given type if it is true.
func jobCondition(j *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i, c := range j.Status.Conditions {
		if c.Type == t && c.Status == corev1.ConditionTrue {
			return &j.Status.Conditions[i]
		}
	}
	return nil
}

// runLabels returns the labels of the objects of a run.
func runLabels(res *dbv1alpha1.AtlasSchema, id string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "atlas-runner",
		"app.kubernetes.io/managed-by": "atlas-operator",
		labelRunOwner:                  runOwnerLabel(res.Name),
		labelRunID:                     id,
	}
}

// runOwnerLabel returns the value of the labelRunOwner label of the runs of the
// resource with the given name. A label value has at most 63 characters, so a
// longer name is cut and suffixed with its hash to stay unique.
func runOwnerLabel(name string) string {
	if len(name) <= 63 {
		return name
	}
	h := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:52], "-.") + "-" + hex.EncodeToString(h[:5])
}

// runJobName returns the name of the Job of a run. It fits the 63 characters
// of the "job-name" label the Job controller sets on its pods.
func runJobName(name, id string) string {
	return strings.TrimRight(truncate(name, 63-len(id)-1), "-.") + "-" + id
}

// newRunID returns a random run ID.
func newRunID() (string, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
