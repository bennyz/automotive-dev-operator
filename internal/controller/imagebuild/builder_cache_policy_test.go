package imagebuild

import (
	"testing"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
)

func TestBuilderCachePolicyPipelineParameter(t *testing.T) {
	for _, tc := range []struct {
		name          string
		buildPolicy   string
		defaultPolicy string
		want          string
	}{
		{name: "unset falls back to validate", want: "validate"},
		{name: "explicit validate", buildPolicy: "validate", want: "validate"},
		{name: "explicit reuse", buildPolicy: "reuse", want: "reuse"},
		{name: "operator default reuse", defaultPolicy: "reuse", want: "reuse"},
		{name: "build policy overrides operator default", buildPolicy: "validate", defaultPolicy: "reuse", want: "validate"},
		{name: "build reuse overrides operator validate", buildPolicy: "reuse", defaultPolicy: "validate", want: "reuse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := &automotivev1alpha1.ImageBuild{
				Spec: automotivev1alpha1.ImageBuildSpec{
					AIB: &automotivev1alpha1.AIBSpec{BuilderCachePolicy: tc.buildPolicy},
				},
			}
			opCfg := &automotivev1alpha1.OperatorConfig{}
			if tc.defaultPolicy != "" {
				opCfg.Spec.OSBuilds = &automotivev1alpha1.OSBuildsConfig{
					DefaultBuilderCachePolicy: tc.defaultPolicy,
				}
			}
			params := baseParams(build, opCfg, "", nil, nil)
			found := false
			for _, param := range params {
				if param.Name == "builder-cache-policy" {
					found = true
					if param.Value.StringVal != tc.want {
						t.Fatalf("got %q, want %q", param.Value.StringVal, tc.want)
					}
				}
			}
			if !found {
				t.Fatal("missing builder-cache-policy parameter")
			}
		})
	}
}
