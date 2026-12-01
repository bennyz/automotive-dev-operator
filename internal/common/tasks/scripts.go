// Package tasks provides embedded shell scripts for Tekton pipeline tasks.
package tasks

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/base64"
	"strings"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/oci"
)

//go:embed scripts/common.sh
var commonScript string

//go:embed scripts/find_manifest.sh

// FindManifestScript contains the embedded shell script for finding build manifests.
var FindManifestScript string

//go:embed scripts/build_image.sh
var buildImageScript string

//go:embed scripts/hermeto.sh
var hermetoScript string

// BuildImageScript contains the embedded shell script for building images.
// It is the concatenation of common.sh and build_image.sh.
var BuildImageScript = ""

// BuildImageTaskScript wraps BuildImageScript in a deterministic gzip+base64
// self-extracting launcher so Tekton's place-scripts init container stays well
// below Linux's 128 KiB MAX_ARG_STRLEN execve limit.
var BuildImageTaskScript = ""

//go:embed scripts/push_artifact.sh
var pushArtifactScript string

// PushArtifactScript contains the embedded shell script for pushing artifacts.
var PushArtifactScript = ""

//go:embed scripts/push_artifact_s3.sh
var pushArtifactS3Script string

// PushArtifactS3Script contains the embedded shell script for pushing artifacts to S3.
var PushArtifactS3Script = ""

//go:embed scripts/build_builder.sh
var buildBuilderScript string

//go:embed scripts/builder_cache.sh
var builderCacheScript string

// BuildBuilderScript contains the embedded shell script for building the builder image.
var BuildBuilderScript = ""

//go:embed scripts/flash_image.sh
var flashImageScript string

// FlashImageScript contains the embedded shell script for flashing images via Jumpstarter.
var FlashImageScript = ""

func init() {
	ociVars := oci.Get().ShellVars()
	BuildImageScript = commonScript + "\n" + ociVars + "\n" + hermetoScript + "\n" + builderCacheScript + "\n" + buildImageScript
	BuildImageTaskScript = compressTektonStepScript(BuildImageScript)
	BuildBuilderScript = commonScript + "\n" + builderCacheScript + "\n" + buildBuilderScript
	PushArtifactScript = commonScript + "\n" + ociVars + "\n" + pushArtifactScript
	PushArtifactS3Script = commonScript + "\n" + pushArtifactS3Script
	FlashImageScript = commonScript + "\n" + flashImageScript
	SealedOperationScript = commonScript + "\n" + ociVars + "\n" + sealedOperationScript
}

// compressTektonStepScript encodes a large bash script as a deterministic gzip+base64
// self-extracting script so Tekton's place-scripts container does not exceed Linux's
// MAX_ARG_STRLEN (128 KiB) when placing all step scripts via sh -c.
func compressTektonStepScript(script string) string {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		panic(err)
	}
	gz.OS = 255
	if _, err := gz.Write([]byte(script)); err != nil {
		panic(err)
	}
	if err := gz.Close(); err != nil {
		panic(err)
	}

	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	var wrapped strings.Builder
	wrapped.Grow(len(encoded) + len(encoded)/76 + 160)
	wrapped.WriteString("#!/bin/bash\nset -euo pipefail\n_s=$(mktemp /tmp/ado-step.XXXXXX)\nbase64 -d <<'ADO_SCRIPT_EOF' | gzip -dc > \"$_s\"\n")
	for i := 0; i < len(encoded); i += 76 {
		end := min(i+76, len(encoded))
		wrapped.WriteString(encoded[i:end])
		wrapped.WriteByte('\n')
	}
	wrapped.WriteString("ADO_SCRIPT_EOF\nexec bash \"$_s\"\n")
	return wrapped.String()
}

//go:embed scripts/sealed_operation.sh
var sealedOperationScript string

// SealedOperationScript contains the embedded script for AIB sealed operations.
// It is the concatenation of common.sh and sealed_operation.sh.
var SealedOperationScript string
