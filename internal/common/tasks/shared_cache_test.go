package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
)

func TestSharedCacheVolumeAndEnvVars(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		buildTask := GenerateBuildAutomotiveImageTask("test-ns", &BuildConfig{}, "")
		pushTask := GeneratePushArtifactRegistryTask("test-ns", &BuildConfig{})
		s3Task := GeneratePushArtifactS3Task("test-ns", &BuildConfig{})
		if pushTask.Spec.Steps[0].SecurityContext != nil {
			t.Fatalf("push-artifact should keep nil SecurityContext when sharedCache is disabled, got %+v", pushTask.Spec.Steps[0].SecurityContext)
		}

		for taskName, vols := range map[string][]corev1.Volume{
			"build":         buildTask.Spec.Volumes,
			"push-registry": pushTask.Spec.Volumes,
			"push-s3":       s3Task.Spec.Volumes,
		} {
			for _, v := range vols {
				if v.Name == volumeNameSharedCache {
					t.Fatalf("%s task unexpectedly mounted %s when disabled", taskName, volumeNameSharedCache)
				}
			}
		}
	})

	t.Run("enabled mounts hostPath and sets env vars", func(t *testing.T) {
		cfg := &BuildConfig{
			SharedCacheEnabled:     true,
			SharedCacheHostPath:    "/mnt/fast-cache",
			SharedCacheMaxSize:     "40GB",
			SharedCacheDiskMaxSize: "15GB",
			UseMemoryVolumes:       true,
			MemoryVolumeSize:       "12Gi",
		}

		buildTask := GenerateBuildAutomotiveImageTask("test-ns", cfg, "")
		assertHasSharedCacheVolume(t, "build", buildTask.Spec.Volumes, "/mnt/fast-cache")
		assertStepHasSharedCacheMount(t, buildTask.Spec.Steps, PipelineTaskBuildImage)
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "SHARED_CACHE_PATH", SharedCacheMountPath)
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "SHARED_CACHE_MAX_SIZE", "40GB")
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "SHARED_CACHE_DISK_MAX_SIZE", "15GB")
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "VAR_TMP_SIZE", "12Gi")

		pushTask := GeneratePushArtifactRegistryTask("test-ns", cfg)
		assertHasSharedCacheVolume(t, "push-registry", pushTask.Spec.Volumes, "/mnt/fast-cache")
		assertStepHasSharedCacheMount(t, pushTask.Spec.Steps, "push-artifact")
		assertStepHasEnv(t, pushTask.Spec.Steps, "push-artifact", "SHARED_CACHE_PATH", SharedCacheMountPath)
		if pushTask.Spec.Steps[0].SecurityContext == nil || pushTask.Spec.Steps[0].SecurityContext.RunAsUser == nil || *pushTask.Spec.Steps[0].SecurityContext.RunAsUser != 0 {
			t.Fatalf("push-artifact should run as root when sharedCache hostPath is enabled, got %+v", pushTask.Spec.Steps[0].SecurityContext)
		}

		s3Task := GeneratePushArtifactS3Task("test-ns", cfg)
		assertHasSharedCacheVolume(t, "push-s3", s3Task.Spec.Volumes, "/mnt/fast-cache")
		assertStepHasSharedCacheMount(t, s3Task.Spec.Steps, "push-to-s3")
		assertStepHasEnv(t, s3Task.Spec.Steps, "push-to-s3", "SHARED_CACHE_PATH", SharedCacheMountPath)
	})

	t.Run("defaults applied when enabled with empty strings", func(t *testing.T) {
		cfg := &BuildConfig{SharedCacheEnabled: true}
		buildTask := GenerateBuildAutomotiveImageTask("test-ns", cfg, "")
		assertHasSharedCacheVolume(t, "build", buildTask.Spec.Volumes, automotivev1alpha1.DefaultSharedCacheHostPath)
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "SHARED_CACHE_MAX_SIZE", automotivev1alpha1.DefaultSharedCacheMaxSize)
		assertStepHasEnv(t, buildTask.Spec.Steps, PipelineTaskBuildImage, "SHARED_CACHE_DISK_MAX_SIZE", automotivev1alpha1.DefaultSharedCacheDiskMaxSize)
	})
}

func assertHasSharedCacheVolume(t *testing.T, taskName string, vols []corev1.Volume, wantHostPath string) {
	t.Helper()
	for _, v := range vols {
		if v.Name != volumeNameSharedCache {
			continue
		}
		if v.HostPath == nil {
			t.Fatalf("%s: %s volume has nil HostPath", taskName, volumeNameSharedCache)
		}
		if v.HostPath.Path != wantHostPath {
			t.Fatalf("%s: hostPath=%q, want %q", taskName, v.HostPath.Path, wantHostPath)
		}
		if v.HostPath.Type == nil || *v.HostPath.Type != corev1.HostPathDirectoryOrCreate {
			t.Fatalf("%s: hostPath type=%v, want DirectoryOrCreate", taskName, v.HostPath.Type)
		}
		return
	}
	t.Fatalf("%s: missing %s volume", taskName, volumeNameSharedCache)
}

func assertStepHasSharedCacheMount(t *testing.T, steps []tektonv1.Step, stepName string) {
	t.Helper()
	for _, s := range steps {
		if s.Name != stepName {
			continue
		}
		for _, vm := range s.VolumeMounts {
			if vm.Name == volumeNameSharedCache && vm.MountPath == SharedCacheMountPath {
				return
			}
		}
		t.Fatalf("step %q missing volumeMount %s -> %s", stepName, volumeNameSharedCache, SharedCacheMountPath)
	}
	t.Fatalf("step %q not found", stepName)
}

func assertStepHasEnv(t *testing.T, steps []tektonv1.Step, stepName, envName, wantVal string) {
	t.Helper()
	for _, s := range steps {
		if s.Name != stepName {
			continue
		}
		for _, e := range s.Env {
			if e.Name == envName {
				if e.Value != wantVal {
					t.Fatalf("step %q env %s=%q, want %q", stepName, envName, e.Value, wantVal)
				}
				return
			}
		}
		t.Fatalf("step %q missing env %s", stepName, envName)
	}
	t.Fatalf("step %q not found", stepName)
}

func TestCompressFileAtomicStreamingSHA256(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available on host")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "disk.raw")
	dst := filepath.Join(dir, "disk.raw.gz")
	shaOut := filepath.Join(dir, "disk.sha256")
	payload := strings.Repeat("automotive-os-build-performance-test-data-0123456789\n", 1024)
	if err := os.WriteFile(src, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}

	fns := shellFunctions(t, buildImageScript, "compress_stream() {", "tar_path_atomic() {")
	script := `set -euo pipefail
COMPRESSION=gzip
GZIP_COMPRESSOR=gzip
` + fns + `
compress_file_atomic "$SRC" "$DST" "$SHA_OUT"
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "SRC="+src, "DST="+dst, "SHA_OUT="+shaOut)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compress_file_atomic failed: %v\n%s", err, out)
	}

	compressed, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(compressed)
	want := hex.EncodeToString(sum[:])

	gotBytes, err := os.ReadFile(shaOut)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(gotBytes)); got != want {
		t.Fatalf("streamed sha256=%q, want %q", got, want)
	}

	if out, err := exec.Command("gzip", "-t", dst).CombinedOutput(); err != nil {
		t.Fatalf("gzip -t failed: %v\n%s", err, out)
	}
}

func TestInstallOrasUsesNodeCache(t *testing.T) {
	dir := t.TempDir()
	arch := "amd64"
	if out, err := exec.Command("uname", "-m").Output(); err == nil {
		m := strings.TrimSpace(string(out))
		if m == "arm64" || m == "aarch64" {
			arch = "arm64"
		}
	}
	toolsDir := filepath.Join(dir, "cache", "tools")
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		t.Fatal(err)
	}
	fakeOras := filepath.Join(toolsDir, "oras-1.2.0-"+arch)
	if err := os.WriteFile(fakeOras, []byte("#!/bin/sh\necho 'Version: 1.2.0'\n"), 0755); err != nil {
		t.Fatal(err)
	}

	installFn := shellFunctions(t, commonScript, "install_oras() {", "# --- Validation ---")
	script := `set -euo pipefail
OCI_TOOLS_BASE=/nonexistent
HOME="$TEST_HOME"
SHARED_CACHE_PATH="$TEST_CACHE"
SECURE_BUILD=false
# Ensure oras is not already on PATH and fail if curl is attempted.
PATH="/usr/bin:/bin"
curl() { echo "ERROR: unexpected curl invocation" >&2; exit 99; }
` + installFn + `
install_oras
echo "ORAS_BIN=$ORAS_BIN"
"$ORAS_BIN" version
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "TEST_HOME="+filepath.Join(dir, "home"), "TEST_CACHE="+filepath.Join(dir, "cache"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install_oras node cache failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "loaded from node cache") {
		t.Fatalf("expected node cache load message, got:\n%s", out)
	}
}

func TestDiskCacheSaveAndRestore(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available on host")
	}
	dir := t.TempDir()
	ws1 := filepath.Join(dir, "ws1")
	ws2 := filepath.Join(dir, "ws2")
	cacheDir := filepath.Join(dir, "disk-cache")
	for _, d := range []string{ws1, ws2, cacheDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws1, "autosd-qemu.qcow2.gz"), []byte("fake-compressed-disk"), 0600); err != nil {
		t.Fatal(err)
	}

	restoreFns := shellFunctions(t, buildImageScript, "compute_disk_cache_key() {", "import_container_for_disk() {")
	saveFns := shellFunctions(t, buildImageScript, "save_disk_cache() {", "record_artifact_integrity() {")

	script := `set -euo pipefail
SHARED_CACHE_ACTIVE=true
SHARED_CACHE_DISK_MAX_SIZE=10GB
SHARED_DISK_CACHE="$TEST_CACHE"
BUILDER_IMAGE="registry:5000/ns/aib-build@sha256:` + strings.Repeat("a", 64) + `"
ARCH=aarch64
TARGET=qemu
EXPORT_FORMAT=qcow2
COMPRESSION=gzip
EXPORT_FILE=autosd-qemu.qcow2
EXT_FILE=.gz
EXT_DIR=.tar.gz
AIB_EXTRA_ARGS=()
DISK_CACHE_HIT=false
DISK_CACHE_KEY=""
CACHED_ARTIFACT_DIGEST=""
FINAL_NAME="autosd-qemu.qcow2.gz"
log_elapsed() { :; }
` + restoreFns + saveFns + `
WORKSPACE_PATH="$WS1"
if try_restore_disk_cache "sha256:` + strings.Repeat("b", 64) + `"; then
  echo "UNEXPECTED_HIT"
  exit 1
fi
[ -n "$DISK_CACHE_KEY" ]
save_disk_cache "$DISK_CACHE_KEY" "sha256:` + strings.Repeat("c", 64) + `"

# Second build with different workspace hits the cache.
WORKSPACE_PATH="$WS2"
FINAL_NAME=""
DISK_CACHE_HIT=false
CACHED_ARTIFACT_DIGEST=""
try_restore_disk_cache "sha256:` + strings.Repeat("b", 64) + `"
echo "HIT=$DISK_CACHE_HIT FINAL=$FINAL_NAME DIGEST=$CACHED_ARTIFACT_DIGEST"
cat "$WS2/autosd-qemu.qcow2.gz"
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "TEST_CACHE="+cacheDir, "WS1="+ws1, "WS2="+ws2)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("disk cache save/restore failed: %v\n%s", err, out)
	}
	want := "HIT=true FINAL=autosd-qemu.qcow2.gz DIGEST=sha256:" + strings.Repeat("c", 64)
	if !strings.Contains(string(out), want) || !strings.Contains(string(out), "fake-compressed-disk") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestDetectRegistryProtocolFastPathInternalRegistry(t *testing.T) {
	idx := strings.Index(commonScript, "detect_registry_protocol() {")
	if idx < 0 {
		t.Fatal("detect_registry_protocol missing")
	}
	script := `set -euo pipefail
INTERNAL_REGISTRY="image-registry.openshift-image-registry.svc:5000"
curl() { echo "ERROR: unexpected curl probe for internal registry" >&2; exit 99; }
` + commonScript[idx:] + `
flags=$(detect_registry_protocol "$INTERNAL_REGISTRY")
echo "FLAGS=$flags"
`
	cmd := exec.Command("bash", "-c", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("detect_registry_protocol failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "FLAGS=--insecure") {
		t.Fatalf("expected --insecure fast path, got:\n%s", out)
	}
}

func TestOSBuildWrapperCheckpoints(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available on host")
	}
	setupFn := shellFunctions(t, commonScript, "setup_osbuild() {", "# Load custom definitions")
	_, wrapperAndRest, ok := strings.Cut(setupFn, "cat > \"$destPath\" <<'PYEOF'\n")
	if !ok {
		t.Fatal("osbuild wrapper heredoc missing from setup_osbuild")
	}
	wrapperSrc, _, ok := strings.Cut(wrapperAndRest, "\nPYEOF")
	if !ok {
		t.Fatal("osbuild wrapper heredoc terminator missing")
	}

	dir := t.TempDir()
	origScript := filepath.Join(dir, "osbuild.orig")
	wrapperPath := filepath.Join(dir, "osbuild")
	if err := os.WriteFile(origScript, []byte("#!/usr/bin/python3\nimport sys\nprint('ARGS:' + '|'.join(sys.argv[1:]))\n"), 0755); err != nil {
		t.Fatal(err)
	}
	patchedWrapper := strings.ReplaceAll(wrapperSrc, "/run/osbuild/osbuild.orig", origScript)
	if err := os.WriteFile(wrapperPath, []byte(patchedWrapper), 0755); err != nil {
		t.Fatal(err)
	}

	t.Run("injects extra checkpoints for matching store", func(t *testing.T) {
		cmd := exec.Command("python3", wrapperPath, "--store", "/_build/osbuild_store", "--checkpoint", "build", "--export", "bootc-archive", "/_build/image.json")
		cmd.Env = append(os.Environ(), "OSBUILD_EXTRA_CHECKPOINTS=build,ostree-commit,bootc-archive", "OSBUILD_CHECKPOINT_STORE=/_build/osbuild_store")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wrapper failed: %v\n%s", err, out)
		}
		got := string(out)
		if !strings.Contains(got, "--checkpoint|ostree-commit|--checkpoint|bootc-archive") {
			t.Fatalf("missing injected checkpoints: %s", got)
		}
		if strings.Count(got, "build|") > 1 {
			t.Fatalf("duplicate existing checkpoint 'build' injected: %s", got)
		}
	})

	t.Run("does not inject checkpoints for image-builder ephemeral store", func(t *testing.T) {
		cmd := exec.Command("python3", wrapperPath, "--store", "/var/tmp/aib-123/cache/osbuild-store", "--export", "image", "/var/tmp/manifest.json")
		cmd.Env = append(os.Environ(), "OSBUILD_EXTRA_CHECKPOINTS=ostree-commit,bootc-archive", "OSBUILD_CHECKPOINT_STORE=/_build/osbuild_store")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wrapper failed: %v\n%s", err, out)
		}
		if strings.Contains(string(out), "--checkpoint") {
			t.Fatalf("unexpected checkpoints injected for non-target store: %s", out)
		}
	})

	t.Run("strips checkpoints when OSBUILD_STRIP_CHECKPOINTS=true", func(t *testing.T) {
		cmd := exec.Command("python3", wrapperPath, "--store", "/_build/osbuild_store", "--checkpoint", "build", "--checkpoint=rootfs", "--export", "image", "/_build/image.json")
		cmd.Env = append(os.Environ(), "OSBUILD_STRIP_CHECKPOINTS=true")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wrapper failed: %v\n%s", err, out)
		}
		if strings.Contains(string(out), "--checkpoint") {
			t.Fatalf("checkpoints were not stripped: %s", out)
		}
	})
}

func TestTektonTaskScriptsFitPlaceScriptsLimit(t *testing.T) {
	// Linux MAX_ARG_STRLEN is 131072 bytes. Tekton's place-scripts container
	// base64-encodes all step scripts of a Task into a single sh -c argument.
	const maxSafePlaceScriptsBytes = 100 * 1024

	cfg := &BuildConfig{SharedCacheEnabled: true, UseMemoryVolumes: true, MemoryVolumeSize: "12Gi"}
	allTasks := []*tektonv1.Task{
		GenerateBuildAutomotiveImageTask("test-ns", cfg, ""),
		GeneratePushArtifactRegistryTask("test-ns", cfg),
		GeneratePushArtifactS3Task("test-ns", cfg),
		GenerateFlashTask("test-ns", cfg),
		GenerateGitSourceTask("test-ns", cfg),
		GenerateGitSourceDiscoveryTask("test-ns", cfg),
	}
	allTasks = append(allTasks, GenerateSealedTasks("test-ns", cfg)...)

	for _, task := range allTasks {
		totalEncoded := 0
		for _, step := range task.Spec.Steps {
			if step.Script == "" {
				continue
			}
			// base64 expands 3 bytes to 4 bytes, plus ~200 bytes of Tekton wrapper per step.
			totalEncoded += ((len(step.Script)+2)/3)*4 + 200
		}
		if totalEncoded > maxSafePlaceScriptsBytes {
			t.Errorf("task %q estimated place-scripts arg size %d exceeds safe limit %d (Linux MAX_ARG_STRLEN=131072)",
				task.Name, totalEncoded, maxSafePlaceScriptsBytes)
		}
	}

	// Verify BuildImageTaskScript is deterministic and extracts verbatim to BuildImageScript.
	if again := compressTektonStepScript(BuildImageScript); again != BuildImageTaskScript {
		t.Fatal("compressTektonStepScript is not deterministic")
	}
	cmd := exec.Command("bash", "-c", strings.Replace(BuildImageTaskScript, `exec bash "$_s"`, `cat "$_s"; rm -f "$_s"`, 1))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("BuildImageTaskScript extraction failed: %v\n%s", err, out)
	}
	if string(out) != BuildImageScript {
		t.Fatalf("extracted script length=%d, want %d", len(out), len(BuildImageScript))
	}
}
