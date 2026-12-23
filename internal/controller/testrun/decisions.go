package testrun

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"time"

	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"knative.dev/pkg/apis"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/jumpstarter"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/terminal"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/controller/controllerutils"
)

// Decisions of the TestRun phase machine. They work on objects the reconciler
// has already read and do no I/O, so they test without a client.

// runID names everything started for a run: its TaskRun and the lease it
// creates. Being made of the UID, it never names what belonged to a deleted run
// of the same name.
func runID(run *automotivev1alpha1.TestRun) string {
	return "testrun-" + string(run.UID)
}

// planRun looks up what the run's spec leaves to the OperatorConfig. An error
// means that the run cannot start.
func planRun(run *automotivev1alpha1.TestRun, config *automotivev1alpha1.OperatorConfig) (tasks.TestRunPlan, error) {
	flash := run.Spec.Jumpstarter
	var mapping automotivev1alpha1.JumpstarterTargetMapping
	if config.Spec.Jumpstarter != nil {
		mapping = config.Spec.Jumpstarter.TargetMappings[run.Spec.Target]
	}
	selector := cmp.Or(flash.ExporterSelector, mapping.Selector)
	if selector == "" && flash.LeaseName == "" {
		return tasks.TestRunPlan{}, fmt.Errorf("the OperatorConfig's jumpstarter.targetMappings has no selector for target %q; "+
			"add one or set the run's jumpstarter.exporterSelector", run.Spec.Target)
	}
	return tasks.TestRunPlan{
		Spec:        run.Spec,
		LeaseID:     cmp.Or(flash.LeaseName, runID(run)),
		LeaseTags:   jumpstarter.BuildLeaseTags(config.Spec.Jumpstarter.GetDefaultLeaseTags(), run.Name, flash.LeaseTags),
		Selector:    selector,
		FlashCmd:    cmp.Or(flash.FlashCmd, mapping.FlashCmd),
		Boot:        mapping.Test.WithDefaults(),
		BoardWait:   time.Duration(config.Spec.Tests.GetBoardWaitMinutes()) * time.Minute,
		RunnerImage: config.Spec.GetTestRunnerImage(),
	}, nil
}

func buildConfig(config *automotivev1alpha1.OperatorConfig) *tasks.BuildConfig {
	buildConfig := &tasks.BuildConfig{
		GitCloneImage:       config.Spec.GetImages().GetGitCloneImage(),
		FlashTimeoutMinutes: config.Spec.OSBuilds.GetFlashTimeoutMinutes(),
	}
	controllerutils.ApplyTrustedCABundleFromOSBuilds(buildConfig, config.Spec.OSBuilds)
	return buildConfig
}

// observe returns the run's status as its TaskRun has it.
func observe(run *automotivev1alpha1.TestRun, tr *tektonv1.TaskRun) automotivev1alpha1.TestRunStatus {
	status := *run.Status.DeepCopy()
	status.TaskRunName = tr.Name
	status.StartTime = tr.CreationTimestamp.DeepCopy()
	if status.Lease == nil && run.Spec.Jumpstarter.LeaseName == "" {
		status.Lease = &automotivev1alpha1.TestRunLease{ID: runID(run), State: automotivev1alpha1.TestRunLeaseHeld}
	}
	if !tr.IsDone() {
		status.Phase = unfinishedPhase(tr.Status.Steps)
		return status
	}
	status.Phase, status.Message = verdict(tr)
	status.CompletionTime = tr.Status.CompletionTime.DeepCopy()
	// Tekton publishes results only once the TaskRun is done.
	status.Exporter = terminal.TaskResult(tr, tasks.TestRunResultExporter)
	status.SuiteCommit = terminal.TaskResult(tr, tasks.TestRunResultSuiteCommit)
	if millis, err := strconv.ParseInt(terminal.TaskResult(tr, tasks.TestRunResultBootMillis), 10, 64); err == nil {
		status.Measurements = &automotivev1alpha1.TestRunMeasurements{BootMillis: &millis}
	}
	return status
}

// unfinishedPhase is the phase of a run whose TaskRun is not done. All steps of
// a pod start together and wait for their turn, so the current step is the first
// one that has not ended.
func unfinishedPhase(steps []tektonv1.StepState) automotivev1alpha1.TestRunPhase {
	for _, stage := range []struct {
		step  string
		phase automotivev1alpha1.TestRunPhase
	}{
		{tasks.TestRunStepClone, automotivev1alpha1.TestRunPending},
		{tasks.TestRunStepLease, automotivev1alpha1.TestRunWaitingForBoard},
		{tasks.TestRunStepFlash, automotivev1alpha1.TestRunFlashing},
	} {
		i := slices.IndexFunc(steps, func(step tektonv1.StepState) bool { return step.Name == stage.step })
		if i < 0 || steps[i].Terminated != nil {
			continue
		}
		if steps[i].Running == nil {
			return automotivev1alpha1.TestRunPending
		}
		return stage.phase
	}
	if len(steps) == 0 {
		return automotivev1alpha1.TestRunPending
	}
	return automotivev1alpha1.TestRunRunning
}

// verdict judges a finished TaskRun. Only a step that says so blames the image:
// whatever else goes wrong is an Error.
func verdict(tr *tektonv1.TaskRun) (automotivev1alpha1.TestRunPhase, string) {
	failure := terminal.TaskResult(tr, tasks.TestRunResultFailure)
	runError := terminal.TaskResult(tr, tasks.TestRunResultError)
	switch {
	case tr.IsSuccessful():
		return automotivev1alpha1.TestRunPassed, ""
	case failure != "":
		return automotivev1alpha1.TestRunFailed, terminal.Bound(failure, 1024)
	case runError != "":
		return automotivev1alpha1.TestRunError, terminal.Bound(runError, 1024)
	case tr.IsCancelled():
		return automotivev1alpha1.TestRunCancelled, "the run was cancelled"
	default:
		return automotivev1alpha1.TestRunError, terminal.Bound(tr.Status.GetCondition(apis.ConditionSucceeded).GetMessage(), 1024)
	}
}

// mustRelease reports whether a finished run has a lease to release, or a
// release to see through.
func mustRelease(run *automotivev1alpha1.TestRun) bool {
	lease := run.Status.Lease
	if lease == nil {
		return false
	}
	switch lease.State {
	case automotivev1alpha1.TestRunLeaseReleasing:
		return true
	case automotivev1alpha1.TestRunLeaseReleased, automotivev1alpha1.TestRunLeaseReleaseFailed:
		return false
	}
	if run.Status.Phase == automotivev1alpha1.TestRunCancelled || run.Status.Exporter == "" {
		return true
	}
	switch run.Spec.ReleaseLease {
	case automotivev1alpha1.ReleaseLeaseNever:
		return false
	case automotivev1alpha1.ReleaseLeaseOnSuccess:
		return run.Status.Phase != automotivev1alpha1.TestRunFailed
	default:
		return true
	}
}

// releaseState is the state of a lease that the TaskRun releases.
func releaseState(tr *tektonv1.TaskRun) automotivev1alpha1.TestRunLeaseState {
	switch {
	case !tr.IsDone():
		return automotivev1alpha1.TestRunLeaseReleasing
	case tr.IsSuccessful():
		return automotivev1alpha1.TestRunLeaseReleased
	default:
		return automotivev1alpha1.TestRunLeaseReleaseFailed
	}
}
