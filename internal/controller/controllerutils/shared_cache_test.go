package controllerutils

import (
	"testing"

	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
)

func TestApplySharedCacheConfig(t *testing.T) {
	t.Run("nil osBuilds leaves cache disabled", func(t *testing.T) {
		bc := &tasks.BuildConfig{}
		ApplySharedCacheConfig(bc, nil)
		if bc.SharedCacheEnabled {
			t.Fatal("expected SharedCacheEnabled to be false")
		}
	})

	t.Run("disabled shared cache leaves buildConfig unchanged", func(t *testing.T) {
		bc := &tasks.BuildConfig{}
		ApplySharedCacheConfig(bc, &automotivev1alpha1.OSBuildsConfig{
			SharedCache: &automotivev1alpha1.SharedCacheConfig{Enabled: false, HostPath: "/custom"},
		})
		if bc.SharedCacheEnabled || bc.SharedCacheHostPath != "" {
			t.Fatalf("expected disabled shared cache to leave BuildConfig untouched, got %+v", bc)
		}
	})

	t.Run("enabled applies defaults", func(t *testing.T) {
		bc := &tasks.BuildConfig{}
		ApplySharedCacheConfig(bc, &automotivev1alpha1.OSBuildsConfig{
			SharedCache: &automotivev1alpha1.SharedCacheConfig{Enabled: true},
		})
		if !bc.SharedCacheEnabled {
			t.Fatal("expected SharedCacheEnabled to be true")
		}
		if bc.SharedCacheHostPath != automotivev1alpha1.DefaultSharedCacheHostPath {
			t.Fatalf("hostPath=%q, want %q", bc.SharedCacheHostPath, automotivev1alpha1.DefaultSharedCacheHostPath)
		}
		if bc.SharedCacheMaxSize != automotivev1alpha1.DefaultSharedCacheMaxSize {
			t.Fatalf("maxSize=%q, want %q", bc.SharedCacheMaxSize, automotivev1alpha1.DefaultSharedCacheMaxSize)
		}
		if bc.SharedCacheDiskMaxSize != automotivev1alpha1.DefaultSharedCacheDiskMaxSize {
			t.Fatalf("diskMaxSize=%q, want %q", bc.SharedCacheDiskMaxSize, automotivev1alpha1.DefaultSharedCacheDiskMaxSize)
		}
	})

	t.Run("enabled preserves custom overrides", func(t *testing.T) {
		bc := &tasks.BuildConfig{}
		ApplySharedCacheConfig(bc, &automotivev1alpha1.OSBuildsConfig{
			SharedCache: &automotivev1alpha1.SharedCacheConfig{
				Enabled:          true,
				HostPath:         "/mnt/nvme/ado-cache",
				MaxSize:          "50GB",
				DiskCacheMaxSize: "0",
			},
		})
		if bc.SharedCacheHostPath != "/mnt/nvme/ado-cache" || bc.SharedCacheMaxSize != "50GB" || bc.SharedCacheDiskMaxSize != "0" {
			t.Fatalf("unexpected custom values: %+v", bc)
		}
	})
}
