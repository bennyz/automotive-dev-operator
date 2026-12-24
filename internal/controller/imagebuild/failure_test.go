package imagebuild

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
	"github.com/go-logr/logr"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
	for _, part := range strings.Split(got, " | ") {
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
			if got := r.pipelineRunFailureDetail(context.Background(), failedPipelineRun(tc.task, "task-run")); got != tc.want {
				t.Errorf("message\n got %q\nwant %q", got, tc.want)
			}
			if *requests != tc.wantRequests {
				t.Errorf("made %d log requests, want %d", *requests, tc.wantRequests)
			}
		})
	}
}
