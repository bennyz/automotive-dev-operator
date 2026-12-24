package imagebuild

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	knativev1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The logs are the ends of real failed builds, shortened.
const (
	missingPackageLog = `No match for argument: no-such-package-ts-scripts
Traceback (most recent call last):
  File "/usr/lib/python3.12/site-packages/dnf/base.py", line 2065, in install_specs
    raise dnf.exceptions.MarkingErrors(no_match_group_specs=no_match_group_specs,
dnf.exceptions.MarkingErrors: Problems in request:
missing packages: no-such-package-ts-scripts

The above exception was the direct cause of the following exception:

Traceback (most recent call last):
  File "/usr/lib/automotive-image-builder/mpp/aib-osbuild-mpp", line 935, in resolve
    result = solver.depsolve(DepsolveCmdArgs(transactions=[transaction]))
             ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/usr/lib/python3.12/site-packages/osbuild/solver/dnf.py", line 391, in depsolve
    raise MarkingError(e) from e
osbuild.solver.exceptions.MarkingError: Problems in request:
missing packages: no-such-package-ts-scripts
`
	missingPackageExcerpt = "missing packages: no-such-package-ts-scripts | osbuild.solver.exceptions.MarkingError: Problems in request: | missing packages: no-such-package-ts-scripts"

	failedStageLog = `dracut[I]: *** Installing kernel module dependencies ***
/usr/lib/dracut/dracut-init.sh: line 1081: depmod: command not found
dracut[F]: "depmod -a 6.12.0-290.el10iv.x86_64" failed.
Traceback (most recent call last):
  File "/run/osbuild/bin/org.osbuild.dracut", line 125, in <module>
    r = main(args["tree"], args["options"])
        ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
  File "/usr/lib64/python3.12/subprocess.py", line 571, in run
    raise CalledProcessError(retcode, process.args,
subprocess.CalledProcessError: Command '['chroot', '/run/osbuild/tree', '/usr/bin/dracut']' returned non-zero exit status 1.
mount/efi (org.osbuild.fat): umount: /_build/osbuild_store/tmp/buildroot-tmp-tx1n1t46/mounts/boot/efi unmounted
mount/root (org.osbuild.ext4): umount: /_build/osbuild_store/tmp/buildroot-tmp-tx1n1t46/mounts/ unmounted

⏱  Duration: 1.31s
manifest /_build/image.json failed
Failed
`
	deniedPushLog = `Copying config sha256:e4bd95a4be074e853caf782e73322ac18a7595b8031e6602dd2d91f13aa9e4c9
Writing manifest to image destination
time="2026-12-09T18:21:18Z" level=fatal msg="writing manifest: uploading manifest bootc to registry.example/ns/bc-p1: denied"
ERROR: container push failed
`
)

func TestErrorExcerpt(t *testing.T) {
	for _, tc := range []struct{ name, log, want string }{
		{"missing package", missingPackageLog, missingPackageExcerpt},
		{"failed osbuild stage", failedStageLog,
			"/usr/lib/dracut/dracut-init.sh: line 1081: depmod: command not found" +
				` | dracut[F]: "depmod -a 6.12.0-290.el10iv.x86_64" failed.` +
				" | subprocess.CalledProcessError: Command '['chroot', '/run/osbuild/tree', '/usr/bin/dracut']' returned non-zero exit status 1."},
		{"denied push", deniedPushLog,
			"Writing manifest to image destination" +
				` | time="2026-12-09T18:21:18Z" level=fatal msg="writing manifest: uploading manifest bootc to registry.example/ns/bc-p1: denied"` +
				" | ERROR: container push failed"},
		{"indented dependency problem is not a traceback frame",
			"Traceback (most recent call last):\n  File \"dnf.py\", line 1, in depsolve\n    raise DepsolveError(e)\nDepsolveError: conflicting requests\n  - nothing provides libfoo needed by bar-1.0\n",
			"DepsolveError: conflicting requests | - nothing provides libfoo needed by bar-1.0"},
		{"terminal colours and redrawn progress",
			"downloading 10%\rdownloading 100%\r\n\x1b[1m\x1b[31mERROR: no space left on device\x1b[0m\r\n",
			"downloading 100% | ERROR: no space left on device"},
		{"only noise", "\n⏱  Duration: 1.31s\nmanifest /_build/image.json failed\nFailed\n", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := errorExcerpt(tc.log); got != tc.want {
				t.Errorf("errorExcerpt()\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Notifications carry the message to outside endpoints.
func TestErrorExcerptHidesURLCredentials(t *testing.T) {
	got := errorExcerpt("Cannot download https://bob:hunter2@repo.example/el10/repomd.xml: 401\n" +
		"GET https://bucket.example/image.raw?X-Amz-Credential=AKIA&X-Amz-Signature=abc: 403\n" +
		"pull quay.io/example/os@sha256:0123: not found\n")
	want := "Cannot download https://***@repo.example/el10/repomd.xml: 401" +
		" | GET https://bucket.example/image.raw?*** 403" +
		" | pull quay.io/example/os@sha256:0123: not found"
	if got != want {
		t.Errorf("errorExcerpt()\n got %q\nwant %q", got, want)
	}
}

// The API server rejects an event whose note is over 1024 bytes, and Go and
// Python both put the cause at the end of a long line.
func TestErrorExcerptBoundsLongLines(t *testing.T) {
	line := "Error: " + strings.Repeat("é", 8000) + ": denied\n"
	got := errorExcerpt(strings.Repeat(line, 3))
	if len(got) > 620 {
		t.Errorf("excerpt is %d bytes", len(got))
	}
	for part := range strings.SplitSeq(got, " | ") {
		if !strings.HasPrefix(part, "Error: ") || !strings.HasSuffix(part, ": denied") {
			t.Errorf("shortened line lost its start or its cause: %q", part)
		}
	}
}

// stepLogClient serves the log of one container of one pod, and nothing else.
func stepLogClient(t *testing.T, pod, container, log string) (clientset *kubernetes.Clientset, requests *int) {
	t.Helper()
	requests = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		if r.URL.Path != "/api/v1/namespaces/test-ns/pods/"+pod+"/log" || r.URL.Query().Get("container") != container {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("tailLines") == "" {
			t.Error("the whole log was asked for")
		}
		_, _ = fmt.Fprint(w, log)
	}))
	t.Cleanup(srv.Close)
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return clientset, requests
}

func stepState(name string, exitCode int32, reason string) tektonv1.StepState {
	return tektonv1.StepState{Name: name, Container: "step-" + name, ContainerState: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason},
	}}
}

func failedPipelineRun(task, taskRun string) *tektonv1.PipelineRun {
	return &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "test-ns"},
		Status: tektonv1.PipelineRunStatus{PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
			ChildReferences: []tektonv1.ChildStatusReference{{Name: taskRun, PipelineTaskName: task}},
		}},
	}
}

func TestPipelineRunFailureQuotesFailedStep(t *testing.T) {
	const tektonMessage = `"step-build-image" exited with code 1: Error`
	for _, tc := range []struct {
		name         string
		task         string
		steps        []tektonv1.StepState
		servedPod    string
		want         string
		wantRequests int
	}{
		{
			name: "build step",
			task: tasks.PipelineTaskBuildImage,
			// Tekton ends the steps after a failed one with an exit code as well.
			steps:     []tektonv1.StepState{stepState("find-manifest-file", 0, "Completed"), stepState("build-image", 1, "Error"), stepState("later", 1, "Error")},
			servedPod: "failed-pod", wantRequests: 1,
			want: "Image build failed: " + tektonMessage + ". Last output: " + missingPackageExcerpt,
		},
		{
			name: "pod already gone", task: tasks.PipelineTaskBuildImage,
			steps:     []tektonv1.StepState{stepState("build-image", 1, "Error")},
			servedPod: "another-pod", wantRequests: 1,
			want: "Image build failed: " + tektonMessage,
		},
		{
			name: "no step ran", task: tasks.PipelineTaskBuildImage,
			servedPod: "failed-pod",
			want:      "Image build failed: " + tektonMessage,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskRun := testTaskRun("task-run", true, tektonMessage)
			taskRun.Status.PodName = "failed-pod"
			taskRun.Status.Steps = tc.steps
			clientset, requests := stepLogClient(t, tc.servedPod, "step-build-image", missingPackageLog)
			scheme := newTestSchemeWithTekton()
			r := &ImageBuildReconciler{
				// The run can finish in the cache before its TaskRuns do.
				Client:    fake.NewClientBuilder().WithScheme(scheme).Build(),
				APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(taskRun).Build(),
				Clientset: clientset, Scheme: scheme, Log: logr.Discard(),
			}
			if got := r.pipelineRunFailure(context.Background(), failedPipelineRun(tc.task, "task-run")).message; got != tc.want {
				t.Errorf("message\n got %q\nwant %q", got, tc.want)
			}
			if *requests != tc.wantRequests {
				t.Errorf("made %d log requests, want %d", *requests, tc.wantRequests)
			}
		})
	}
}

func TestPipelineRunFailureReason(t *testing.T) {
	const buildTask = tasks.PipelineTaskBuildImage
	timedOut := string(tektonv1.TaskRunReasonTimedOut)
	for _, tc := range []struct {
		name, task, runReason, taskReason, stepReason string
		want                                          failureReason
	}{
		{name: "build", task: buildTask, stepReason: "Error", want: reasonBuildFailed},
		{name: "disk push", task: "push-disk-artifact", stepReason: "Error", want: reasonPushFailed},
		{name: "S3 upload", task: "push-disk-artifact-s3", stepReason: "Error", want: reasonPushFailed},
		{name: "flash", task: "flash-image", stepReason: "Error", want: reasonFlashFailed},
		{name: "unknown task", task: "custom-step", stepReason: "Error", want: reasonPipelineFailed},
		{name: "out of memory", task: buildTask, stepReason: "OOMKilled", want: reasonOutOfMemory},
		{name: "task timeout", task: buildTask, taskReason: timedOut, stepReason: "Error", want: reasonTimedOut},
		{name: "run timeout", task: "flash-image", runReason: string(tektonv1.PipelineRunReasonTimedOut), stepReason: "Error", want: reasonTimedOut},
		{name: "run timeout, no TaskRun left", runReason: string(tektonv1.PipelineRunReasonTimedOut), want: reasonTimedOut},
		{name: "no TaskRun left", want: reasonPipelineFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := failedPipelineRun(tc.task, "task-run")
			run.Status.Conditions = knativev1.Conditions{{Type: conditionSucceeded, Status: corev1.ConditionFalse, Reason: tc.runReason}}
			scheme := newTestSchemeWithTekton()
			objects := fake.NewClientBuilder().WithScheme(scheme)
			if tc.task != "" {
				taskRun := testTaskRun("task-run", true, "failed")
				taskRun.Status.Conditions[0].Reason = tc.taskReason
				taskRun.Status.PodName = "pod"
				taskRun.Status.Steps = []tektonv1.StepState{stepState("step", 1, tc.stepReason)}
				objects = objects.WithObjects(taskRun)
			}
			clientset, _ := stepLogClient(t, "pod", "step-step", "")
			r := &ImageBuildReconciler{APIReader: objects.Build(), Clientset: clientset, Log: logr.Discard()}
			if got := r.pipelineRunFailure(context.Background(), run).reason; got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func conditionReasons(ib *automotivev1alpha1.ImageBuild) (ready, progressing string) {
	for _, condition := range ib.Status.Conditions {
		switch condition.Type {
		case automotivev1alpha1.ImageBuildConditionReady:
			ready = condition.Reason
		case automotivev1alpha1.ImageBuildConditionProgressing:
			progressing = condition.Reason
		}
	}
	return ready, progressing
}

func TestFinishedBuildKeepsFailureReason(t *testing.T) {
	ib := newTestImageBuild("failed", phaseBuilding, "24h", 0)
	r := newExpiryReconciler(ib)
	r.Clientset, _ = stepLogClient(t, "pod", "step-push", deniedPushLog)
	taskRun := testTaskRun("task-run", true, "exited with code 1")
	taskRun.Status.PodName = "pod"
	taskRun.Status.Steps = []tektonv1.StepState{stepState("push", 1, "Error")}
	if err := r.Create(context.Background(), taskRun); err != nil {
		t.Fatal(err)
	}
	if err := r.finishBuild(context.Background(), &ib, failedPipelineRun("push-disk-artifact", "task-run"), phaseFailed); err != nil {
		t.Fatal(err)
	}
	if ready, progressing := conditionReasons(&ib); ready != string(reasonPushFailed) || progressing != string(reasonPushFailed) {
		t.Errorf("condition reasons = %q, %q", ready, progressing)
	}
	if !strings.HasPrefix(ib.Status.Message, "Disk image push failed: exited with code 1. Last output: ") ||
		ib.Status.TerminalResult.Message != ib.Status.Message {
		t.Errorf("message = %q, terminal result = %q", ib.Status.Message, ib.Status.TerminalResult.Message)
	}
}

func TestAbandonedUploadKeepsFailureReason(t *testing.T) {
	ib := newTestImageBuild("abandoned", phaseUploading, "24h", time.Hour)
	r := newExpiryReconciler(ib)
	if _, err := r.handleUploadingState(context.Background(), &ib); err != nil {
		t.Fatal(err)
	}
	if ready, _ := conditionReasons(&ib); ib.Status.Phase != phaseFailed || ready != string(reasonUploadTimedOut) {
		t.Errorf("phase %s, reason %q", ib.Status.Phase, ready)
	}
}

func failureCounts(target string) map[string]float64 {
	collected := make(chan prometheus.Metric, 1000)
	BuildFailures.Collect(collected)
	close(collected)
	counts := map[string]float64{}
	for metric := range collected {
		var sample io_prometheus_client.Metric
		_ = metric.Write(&sample)
		labels := map[string]string{}
		for _, label := range sample.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["target"] == target {
			counts[labels["reason"]] = sample.GetCounter().GetValue()
		}
	}
	return counts
}

// increase() misses a counter's first value, so every reason starts at zero.
func TestBuildFailuresCountsByReason(t *testing.T) {
	const target = "failure-reasons"
	build := newImageBuild("package", target, "simg", "arm64", timePtr(100), nil)
	handler := newBuildMetricsHandler(prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_active"}), testRetainedGauge(), func(b *automotivev1alpha1.ImageBuild) {
		recordBuildMetrics(b, nil, buildMetricStatus(b))
	})
	build.Status.Phase = phaseBuilding
	handler.OnAdd(build, true)
	before := failureCounts(target)
	if len(before) != len(failureReasons) {
		t.Fatalf("series before any failure: %v", before)
	}

	for _, outcome := range []struct{ phase, reason string }{
		{phaseFailed, string(reasonOutOfMemory)},
		{phaseCancelled, phaseCancelled},
		{phaseCompleted, phaseCompleted},
	} {
		running, finished := build.DeepCopy(), build.DeepCopy()
		running.UID, finished.UID = types.UID(outcome.phase), types.UID(outcome.phase)
		finished.Status.Phase = outcome.phase
		setImageBuildConditions(finished, outcome.phase, outcome.reason, "done")
		handler.OnUpdate(running, finished)
	}
	for reason, count := range failureCounts(target) {
		want := 0.0
		if reason == string(reasonOutOfMemory) || reason == phaseCancelled {
			want = 1
		}
		if count != want {
			t.Errorf("%s counted %v times, want %v", reason, count, want)
		}
	}
}
