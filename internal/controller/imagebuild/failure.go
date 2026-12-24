package imagebuild

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// failureLogLines is how much of a failed step's log is searched for its
	// error. osbuild and Python print more after the error than its few lines.
	failureLogLines   = 200
	failureLogTimeout = 10 * time.Second

	// An event's note is limited to 1024 bytes and carries more than the
	// excerpt, so the two together keep an excerpt near 600.
	excerptLines     = 3
	excerptLineBytes = 200
)

var (
	// excerptNoise matches what follows or surrounds an error without saying
	// what it was: tracebacks around their exceptions, and osbuild unmounting
	// and closing a stage.
	excerptNoise = regexp.MustCompile(`^(Traceback \(most recent call last\):$|The above exception was |During handling of the above exception|  File "| {4}|\s*[~^]+$|⏱|Failed$|manifest \S+ failed$|mount/\S+ \(org\.osbuild\.\S+\): umount: )`)

	ansiSequence = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	urlUserinfo  = regexp.MustCompile(`://[^/@\s]+@`)
	urlQuery     = regexp.MustCompile(`(://[^\s?'"]+)\?[^\s'"]+`)
)

// failureReason is why a build failed, as its conditions and
// ado_build_failures_total report it.
type failureReason string

const (
	reasonInvalidConfiguration  failureReason = "InvalidConfiguration"
	reasonSourceFailed          failureReason = "SourceFailed"
	reasonUploadTimedOut        failureReason = "UploadTimedOut"
	reasonUploadFailed          failureReason = "UploadFailed"
	reasonBuildCacheUnavailable failureReason = "BuildCacheUnavailable"
	reasonBuildFailed           failureReason = "BuildFailed"
	reasonPushFailed            failureReason = "PushFailed"
	reasonFlashFailed           failureReason = "FlashFailed"
	reasonOutOfMemory           failureReason = "OutOfMemory"
	reasonTimedOut              failureReason = "TimedOut"
	reasonPipelineFailed        failureReason = "PipelineFailed"
)

// failureReasons is every reason a build can count under in
// ado_build_failures_total, which like ado_build_total includes cancellations.
var failureReasons = []failureReason{
	reasonInvalidConfiguration, reasonSourceFailed, reasonUploadTimedOut, reasonUploadFailed,
	reasonBuildCacheUnavailable, reasonBuildFailed, reasonPushFailed, reasonFlashFailed,
	reasonOutOfMemory, reasonTimedOut, reasonPipelineFailed, phaseCancelled,
}

// buildFailure is what a failed build reports about itself.
type buildFailure struct {
	reason  failureReason
	message string
}

// pipelineTaskFailures describes the failure of each task of the build pipeline.
var pipelineTaskFailures = map[string]buildFailure{
	tasks.PipelineTaskBuildImage: {reasonBuildFailed, "Image build failed"},
	pipelineTaskPushDisk:         {reasonPushFailed, "Disk image push failed"},
	pipelineTaskPushS3:           {reasonPushFailed, "S3 upload failed"},
	pipelineTaskFlash:            {reasonFlashFailed, "Flash failed"},
}

// pipelineRunFailure explains a failed run by its first failed task.
func (r *ImageBuildReconciler) pipelineRunFailure(ctx context.Context, pipelineRun *tektonv1.PipelineRun) buildFailure {
	failure := buildFailure{reasonPipelineFailed, pipelineRunFailureMessage(pipelineRun)}
	timedOut := pipelineRun.Status.GetCondition(conditionSucceeded).GetReason() == string(tektonv1.PipelineRunReasonTimedOut)
	for _, child := range pipelineRun.Status.ChildReferences {
		// Read live: the cache may not show the TaskRuns of a finished run
		// finished yet.
		taskRun := &tektonv1.TaskRun{}
		if err := r.APIReader.Get(ctx, types.NamespacedName{
			Name:      child.Name,
			Namespace: pipelineRun.Namespace,
		}, taskRun); err != nil {
			continue
		}
		if !isTaskRunCompleted(taskRun) || isTaskRunSuccessful(taskRun) {
			continue
		}
		known, ok := pipelineTaskFailures[child.PipelineTaskName]
		if !ok {
			known = buildFailure{reasonPipelineFailed, fmt.Sprintf("Task %q failed", child.PipelineTaskName)}
		}
		failure = buildFailure{known.reason, r.taskFailureMessage(ctx, taskRun, known.message)}
		if step := failedStep(taskRun); step != nil && step.Terminated.Reason == "OOMKilled" {
			failure.reason = reasonOutOfMemory
		}
		timedOut = timedOut || taskRun.Status.GetCondition(conditionSucceeded).GetReason() == string(tektonv1.TaskRunReasonTimedOut)
		break
	}
	if timedOut {
		failure.reason = reasonTimedOut
	}
	return failure
}

func failedStep(tr *tektonv1.TaskRun) *tektonv1.StepState {
	for i := range tr.Status.Steps {
		if step := &tr.Status.Steps[i]; step.Terminated != nil && step.Terminated.ExitCode != 0 {
			return step
		}
	}
	return nil
}

// failBuild ends a build that did not get as far as a finished PipelineRun.
func (r *ImageBuildReconciler) failBuild(ctx context.Context, imageBuild *automotivev1alpha1.ImageBuild, reason failureReason, message string) error {
	return r.updateStatusFromRun(ctx, imageBuild, nil, phaseFailed, string(reason), message)
}

// taskFailureMessage says that a task failed, how Tekton saw it end, and what
// its failed step printed last. The build outlives the pod and its log, so its
// message is where the cause is kept.
func (r *ImageBuildReconciler) taskFailureMessage(ctx context.Context, tr *tektonv1.TaskRun, label string) string {
	message := taskRunFailureMessage(tr, label)
	if output := r.failedStepOutput(ctx, tr); output != "" {
		message += ". Last output: " + output
	}
	return message
}

// failedStepOutput returns the end of the failed step's log, or "" when no step
// ran or its log is gone: a pod that timed out or was evicted takes it along.
func (r *ImageBuildReconciler) failedStepOutput(ctx context.Context, tr *tektonv1.TaskRun) string {
	step := failedStep(tr)
	if step == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, failureLogTimeout)
	defer cancel()
	log, err := r.Clientset.CoreV1().Pods(tr.Namespace).GetLogs(tr.Status.PodName, &corev1.PodLogOptions{
		Container: step.Container,
		TailLines: new(int64(failureLogLines)),
	}).DoRaw(ctx)
	if err != nil {
		r.Log.Error(err, "Failed to read the log of a failed step", "taskRun", tr.Name, "pod", tr.Status.PodName)
		return ""
	}
	return errorExcerpt(string(log))
}

// errorExcerpt returns the last lines of a log that say something about an
// error, on one line, short enough for an event and without URL credentials.
func errorExcerpt(log string) string {
	lines := strings.Split(strings.ToValidUTF8(log, "�"), "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < excerptLines; i-- {
		line := printable(lines[i])
		if excerptNoise.MatchString(line) || strings.TrimSpace(line) == "" {
			continue
		}
		line = urlUserinfo.ReplaceAllString(strings.TrimSpace(line), "://***@")
		line = urlQuery.ReplaceAllString(line, "$1?***")
		kept = append(kept, shortenMiddle(line, excerptLineBytes))
	}
	slices.Reverse(kept)
	return strings.Join(kept, " | ")
}

// printable is a log line as a terminal would end up showing it.
func printable(line string) string {
	line = strings.TrimRight(line, "\r")
	line = line[strings.LastIndexByte(line, '\r')+1:]
	return strings.Map(func(char rune) rune {
		if unicode.IsControl(char) {
			return ' '
		}
		return char
	}, ansiSequence.ReplaceAllString(line, ""))
}

// shortenMiddle keeps both ends of a long line: the start says what failed, and
// wrapped errors end with the cause.
func shortenMiddle(line string, limit int) string {
	if len(line) <= limit {
		return line
	}
	const gap = "…"
	half := (limit - len(gap)) / 2
	return strings.ToValidUTF8(line[:half], "") + gap + strings.ToValidUTF8(line[len(line)-half:], "")
}
