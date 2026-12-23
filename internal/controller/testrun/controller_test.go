package testrun

import (
	"strings"
	"testing"
	"time"

	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"knative.dev/pkg/apis"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/terminal"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/controller/controllerutils"
)

const testID = "testrun-uid-1"

func newRun(change func(*api.TestRun)) *api.TestRun {
	run := &api.TestRun{
		ObjectMeta: metav1.ObjectMeta{Name: "smoke", Namespace: "ns", UID: "uid-1"},
		Spec: api.TestRunSpec{
			Image:          api.TestRunImage{Ref: "quay.io/org/disk@sha256:" + strings.Repeat("a", 64)},
			Target:         "ride4",
			Jumpstarter:    api.FlashSpec{ClientConfigSecretRef: "client", LeaseDuration: "03:00:00"},
			ReleaseLease:   api.ReleaseLeaseOnSuccess,
			TimeoutMinutes: 60,
		},
	}
	if change != nil {
		change(run)
	}
	return run
}

func newConfig() *api.OperatorConfig {
	return &api.OperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: controllerutils.OperatorNamespace()},
		Spec: api.OperatorConfigSpec{
			FeatureGates: map[string]bool{"TestRuns": true},
			Jumpstarter: &api.JumpstarterConfig{TargetMappings: map[string]api.JumpstarterTargetMapping{
				"ride4": {Selector: "board=ride4", FlashCmd: "flash it", Test: &api.BootCheckConfig{PowerDriver: "dutlink.power"}},
			}},
		},
	}
}

// done ends a TaskRun with the given results.
func done(tr *tektonv1.TaskRun, status corev1.ConditionStatus, message string, results map[string]string) {
	now := metav1.NewTime(time.Unix(1_800_000_000, 0))
	tr.Status.CompletionTime = &now
	tr.Status.SetCondition(&apis.Condition{Type: apis.ConditionSucceeded, Status: status, Message: message})
	for name, value := range results {
		tr.Status.Results = append(tr.Status.Results, tektonv1.TaskRunResult{Name: name, Type: tektonv1.ResultsTypeString, Value: *tektonv1.NewStructuredValues(value)})
	}
}

func TestVerdict(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      corev1.ConditionStatus
		message     string
		results     map[string]string
		cancelled   bool
		wantPhase   api.TestRunPhase
		wantMessage string
	}{
		{name: "passed", status: corev1.ConditionTrue, wantPhase: api.TestRunPassed},
		{name: "passed before the cancel reached it", status: corev1.ConditionTrue, cancelled: true, wantPhase: api.TestRunPassed},
		{name: "image failed", status: corev1.ConditionFalse, results: map[string]string{"failure": "no boot"}, wantPhase: api.TestRunFailed, wantMessage: "no boot"},
		{name: "could not judge", status: corev1.ConditionFalse, results: map[string]string{"error": "no board"}, wantPhase: api.TestRunError, wantMessage: "no board"},
		{name: "flash failed", status: corev1.ConditionFalse, message: "step-flash exited with code 1", wantPhase: api.TestRunError, wantMessage: "step-flash exited with code 1"},
		{name: "cancelled", status: corev1.ConditionFalse, message: "cancelled", cancelled: true, wantPhase: api.TestRunCancelled, wantMessage: "the run was cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &tektonv1.TaskRun{}
			if tc.cancelled {
				tr.Spec.Status = tektonv1.TaskRunSpecStatusCancelled
			}
			done(tr, tc.status, tc.message, tc.results)
			if phase, message := verdict(tr); phase != tc.wantPhase || message != tc.wantMessage {
				t.Errorf("verdict = %s, %q, want %s, %q", phase, message, tc.wantPhase, tc.wantMessage)
			}
		})
	}
}

func TestUnfinishedPhase(t *testing.T) {
	step := func(name, state string) tektonv1.StepState {
		s := tektonv1.StepState{Name: name}
		switch state {
		case "running":
			s.Running = &corev1.ContainerStateRunning{}
		case "ended":
			s.Terminated = &corev1.ContainerStateTerminated{}
		default:
			s.Waiting = &corev1.ContainerStateWaiting{}
		}
		return s
	}
	for _, tc := range []struct {
		name string
		// states of the steps clone, lease, flash, boot and suite, "" for a step
		// the run does not have.
		states [5]string
		want   api.TestRunPhase
	}{
		{name: "no pod yet", want: api.TestRunPending},
		{name: "pod starting", states: [5]string{"", "waiting", "waiting", "waiting", ""}, want: api.TestRunPending},
		{name: "cloning", states: [5]string{"running", "running", "running", "running", "running"}, want: api.TestRunPending},
		{name: "waiting for a board", states: [5]string{"ended", "running", "running", "running", "running"}, want: api.TestRunWaitingForBoard},
		{name: "flashing", states: [5]string{"", "ended", "running", "running", ""}, want: api.TestRunFlashing},
		{name: "booting", states: [5]string{"", "ended", "ended", "running", "running"}, want: api.TestRunRunning},
		{name: "booting without a flash", states: [5]string{"", "ended", "", "running", ""}, want: api.TestRunRunning},
		{name: "in the suite", states: [5]string{"", "ended", "ended", "ended", "running"}, want: api.TestRunRunning},
		{name: "every step ended", states: [5]string{"", "ended", "ended", "ended", ""}, want: api.TestRunRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []tektonv1.StepState
			for i, name := range []string{"clone", "lease", "flash", "boot", "suite"} {
				if tc.states[i] != "" {
					steps = append(steps, step(name, tc.states[i]))
				}
			}
			if got := unfinishedPhase(steps); got != tc.want {
				t.Errorf("phase = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestMustRelease(t *testing.T) {
	// want has the answer per policy: Always, OnSuccess, Never.
	for _, tc := range []struct {
		phase    api.TestRunPhase
		exporter string
		want     [3]bool
	}{
		{api.TestRunPassed, "board-1", [3]bool{true, true, false}},
		{api.TestRunFailed, "board-1", [3]bool{true, false, false}},
		{api.TestRunError, "board-1", [3]bool{true, true, false}},
		{api.TestRunError, "", [3]bool{true, true, true}},
		{api.TestRunCancelled, "board-1", [3]bool{true, true, true}},
		{api.TestRunCancelled, "", [3]bool{true, true, true}},
	} {
		for i, policy := range []api.LeaseReleasePolicy{api.ReleaseLeaseAlways, api.ReleaseLeaseOnSuccess, api.ReleaseLeaseNever} {
			for state, want := range map[api.TestRunLeaseState]bool{
				api.TestRunLeaseHeld:          tc.want[i],
				api.TestRunLeaseReleasing:     true,
				api.TestRunLeaseReleased:      false,
				api.TestRunLeaseReleaseFailed: false,
			} {
				run := newRun(func(run *api.TestRun) {
					run.Spec.ReleaseLease = policy
					run.Status = api.TestRunStatus{Phase: tc.phase, Exporter: tc.exporter, Lease: &api.TestRunLease{ID: testID, State: state}}
				})
				if got := mustRelease(run); got != want {
					t.Errorf("%s on %q, policy %s, lease %s: release = %v, want %v", tc.phase, tc.exporter, policy, state, got, want)
				}
			}
		}
	}
	if mustRelease(newRun(func(run *api.TestRun) { run.Status.Phase = api.TestRunPassed })) {
		t.Error("a run that created no lease must not release one")
	}
}

func TestPlanRun(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		change                  func(*api.TestRun)
		wantLease, wantSelector string
		wantFlashCmd, wantPower string
		wantErr                 string
	}{
		{name: "target mapping", wantLease: testID, wantSelector: "board=ride4", wantFlashCmd: "flash it", wantPower: "dutlink.power"},
		{name: "overrides", change: func(run *api.TestRun) {
			run.Spec.Jumpstarter.ExporterSelector, run.Spec.Jumpstarter.FlashCmd = "name=mine", "flash mine"
		}, wantLease: testID, wantSelector: "name=mine", wantFlashCmd: "flash mine", wantPower: "dutlink.power"},
		{name: "unknown target", change: func(run *api.TestRun) { run.Spec.Target = "rpi" }, wantErr: `no selector for target "rpi"`},
		{name: "unknown target on a leased board", change: func(run *api.TestRun) {
			run.Spec.Target, run.Spec.Jumpstarter.LeaseName = "rpi", "mine"
		}, wantLease: "mine", wantPower: "power"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planRun(newRun(tc.change), newConfig())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if plan.LeaseID != tc.wantLease || plan.Selector != tc.wantSelector || plan.FlashCmd != tc.wantFlashCmd || plan.Boot.PowerDriver != tc.wantPower {
				t.Errorf("plan = lease %q, selector %q, flash %q, power %q", plan.LeaseID, plan.Selector, plan.FlashCmd, plan.Boot.PowerDriver)
			}
			if plan.BoardWait != 30*time.Minute || plan.Boot.ReadyPattern != "login:" || plan.RunnerImage != api.DefaultJumpstarterImage || plan.LeaseTags != "platform=caib,build-name=smoke" {
				t.Errorf("defaults = %+v", plan)
			}
		})
	}
}

// world is a cluster with one TestRun in it.
type world struct {
	t      *testing.T
	client client.Client
	r      *Reconciler
}

func newWorld(t *testing.T, objects ...client.Object) world {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(api.AddToScheme(scheme))
	utilruntime.Must(tektonv1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&api.TestRun{}, &tektonv1.TaskRun{}).Build()
	return world{t: t, client: c, r: &Reconciler{Client: c, APIReader: c, Scheme: scheme}}
}

func (w world) reconcile() api.TestRunStatus {
	w.t.Helper()
	key := client.ObjectKey{Name: "smoke", Namespace: "ns"}
	if _, err := w.r.Reconcile(w.t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		w.t.Fatal(err)
	}
	run := &api.TestRun{}
	if err := w.client.Get(w.t.Context(), key, run); err != nil {
		w.t.Fatal(err)
	}
	return run.Status
}

// taskRun returns a TaskRun, or nil when there is none.
func (w world) taskRun(name string) *tektonv1.TaskRun {
	w.t.Helper()
	tr := &tektonv1.TaskRun{}
	if err := w.client.Get(w.t.Context(), client.ObjectKey{Name: name, Namespace: "ns"}, tr); err != nil {
		if client.IgnoreNotFound(err) != nil {
			w.t.Fatal(err)
		}
		return nil
	}
	return tr
}

func (w world) end(name string, status corev1.ConditionStatus, results map[string]string) {
	w.t.Helper()
	tr := w.taskRun(name)
	if tr == nil {
		w.t.Fatalf("there is no TaskRun %s", name)
	}
	done(tr, status, "message", results)
	if err := w.client.Status().Update(w.t.Context(), tr); err != nil {
		w.t.Fatal(err)
	}
}

func (w world) expect(status api.TestRunStatus, phase api.TestRunPhase, lease api.TestRunLeaseState) {
	w.t.Helper()
	var got api.TestRunLeaseState
	if status.Lease != nil {
		got = status.Lease.State
	}
	if status.Phase != phase || got != lease {
		w.t.Fatalf("phase %s (%s), lease %q, want %s, %q", status.Phase, status.Message, got, phase, lease)
	}
}

func TestReconcilePassingRun(t *testing.T) {
	w := newWorld(t, newRun(nil), newConfig())
	w.expect(w.reconcile(), api.TestRunPending, api.TestRunLeaseHeld)
	tr := w.taskRun(testID)
	if tr == nil || !metav1.IsControlledBy(tr, newRun(nil)) || tr.Spec.ServiceAccountName != api.BuildServiceAccountName {
		t.Fatalf("TaskRun = %+v", tr)
	}

	w.end(testID, corev1.ConditionTrue, map[string]string{
		tasks.TestRunResultExporter: "board-1", tasks.TestRunResultBootMillis: "41200", tasks.TestRunResultSuiteCommit: "abc",
	})
	status := w.reconcile()
	w.expect(status, api.TestRunPassed, api.TestRunLeaseHeld)
	if status.Exporter != "board-1" || status.SuiteCommit != "abc" || status.Measurements == nil || *status.Measurements.BootMillis != 41200 || status.CompletionTime == nil {
		t.Errorf("status = %+v", status)
	}

	w.expect(w.reconcile(), api.TestRunPassed, api.TestRunLeaseReleasing)
	w.end(testID+"-release", corev1.ConditionTrue, nil)
	w.expect(w.reconcile(), api.TestRunPassed, api.TestRunLeaseReleased)
}

func TestReconcileKeepsBoard(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*api.TestRun)
		lease  api.TestRunLeaseState
	}{
		"of a failed image": {lease: api.TestRunLeaseHeld},
		"of a named lease": {change: func(run *api.TestRun) {
			run.Spec.Jumpstarter.LeaseName, run.Spec.ReleaseLease = "mine", api.ReleaseLeaseAlways
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, newRun(tc.change), newConfig())
			w.reconcile()
			w.end(testID, corev1.ConditionFalse, map[string]string{tasks.TestRunResultExporter: "board-1", tasks.TestRunResultFailure: "no boot"})
			w.reconcile()
			w.expect(w.reconcile(), api.TestRunFailed, tc.lease)
			if w.taskRun(testID+"-release") != nil {
				t.Error("the lease was released")
			}
		})
	}
}

func TestReconcileDoesNotStart(t *testing.T) {
	gateOff := newConfig()
	gateOff.Spec.FeatureGates = nil
	for name, tc := range map[string]struct {
		change      func(*api.TestRun)
		config      []client.Object
		wantPhase   api.TestRunPhase
		wantMessage string
	}{
		"gate off":          {config: []client.Object{gateOff}, wantPhase: api.TestRunError, wantMessage: "feature gate is off"},
		"no OperatorConfig": {wantPhase: api.TestRunError, wantMessage: "feature gate is off"},
		"unknown target": {change: func(run *api.TestRun) { run.Spec.Target = "rpi" }, config: []client.Object{newConfig()},
			wantPhase: api.TestRunError, wantMessage: "no selector"},
		"cancelled": {change: cancel, config: []client.Object{newConfig()}, wantPhase: api.TestRunCancelled, wantMessage: "before it started"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, append(tc.config, newRun(tc.change))...)
			w.reconcile()
			status := w.reconcile()
			w.expect(status, tc.wantPhase, "")
			if !strings.Contains(status.Message, tc.wantMessage) || status.CompletionTime == nil {
				t.Errorf("status = %+v, want message %q", status, tc.wantMessage)
			}
			if w.taskRun(testID) != nil || w.taskRun(testID+"-release") != nil {
				t.Error("a TaskRun was created")
			}
		})
	}
}

func cancel(run *api.TestRun) {
	run.Annotations = map[string]string{terminal.CancellationAnnotation: "true"}
}

func TestReconcileCancelsStartedRun(t *testing.T) {
	w := newWorld(t, newRun(nil), newConfig())
	w.reconcile()
	run := &api.TestRun{}
	if err := w.client.Get(t.Context(), client.ObjectKey{Name: "smoke", Namespace: "ns"}, run); err != nil {
		t.Fatal(err)
	}
	cancel(run)
	run.Spec.ReleaseLease = api.ReleaseLeaseNever
	if err := w.client.Update(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	w.expect(w.reconcile(), api.TestRunPending, api.TestRunLeaseHeld)
	if !w.taskRun(testID).IsCancelled() {
		t.Fatal("the TaskRun was not cancelled")
	}
	w.end(testID, corev1.ConditionFalse, nil)
	w.expect(w.reconcile(), api.TestRunCancelled, api.TestRunLeaseHeld)
	w.expect(w.reconcile(), api.TestRunCancelled, api.TestRunLeaseReleasing)
	w.end(testID+"-release", corev1.ConditionFalse, nil)
	w.expect(w.reconcile(), api.TestRunCancelled, api.TestRunLeaseReleaseFailed)
	w.expect(w.reconcile(), api.TestRunCancelled, api.TestRunLeaseReleaseFailed)
}

// The run's TaskRun can exist without the run's status saying so, when writing
// the status failed. The run then goes on, whatever changed in between.
func TestReconcileRecoversLostStatus(t *testing.T) {
	config := newConfig()
	w := newWorld(t, newRun(nil), config)
	w.reconcile()
	run := &api.TestRun{}
	if err := w.client.Get(t.Context(), client.ObjectKey{Name: "smoke", Namespace: "ns"}, run); err != nil {
		t.Fatal(err)
	}
	run.Status = api.TestRunStatus{}
	if err := w.client.Status().Update(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if err := w.client.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	status := w.reconcile()
	w.expect(status, api.TestRunPending, api.TestRunLeaseHeld)
	if status.TaskRunName != testID {
		t.Errorf("taskRunName = %q", status.TaskRunName)
	}
}

// The lease is released even when the TaskRun and the target's mapping are gone.
func TestReconcileReleasesAfterLoss(t *testing.T) {
	config := newConfig()
	w := newWorld(t, newRun(nil), config)
	w.reconcile()
	if err := w.client.Delete(t.Context(), w.taskRun(testID)); err != nil {
		t.Fatal(err)
	}
	if err := w.client.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	status := w.reconcile()
	w.expect(status, api.TestRunError, api.TestRunLeaseHeld)
	if !strings.Contains(status.Message, "TaskRun was deleted") {
		t.Errorf("message = %q", status.Message)
	}
	w.expect(w.reconcile(), api.TestRunError, api.TestRunLeaseReleasing)
}
