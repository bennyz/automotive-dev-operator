package controllerutils

import (
	automotivev1alpha1 "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/common/tasks"
)

// ApplySharedCacheConfig maps OSBuilds shared node cache settings into a task BuildConfig.
func ApplySharedCacheConfig(buildConfig *tasks.BuildConfig, osBuilds *automotivev1alpha1.OSBuildsConfig) {
	if buildConfig == nil || osBuilds == nil || !osBuilds.GetSharedCacheEnabled() {
		return
	}
	buildConfig.SharedCacheEnabled = true
	buildConfig.SharedCacheHostPath = osBuilds.SharedCache.GetHostPath()
	buildConfig.SharedCacheMaxSize = osBuilds.SharedCache.GetMaxSize()
	buildConfig.SharedCacheDiskMaxSize = osBuilds.SharedCache.GetDiskCacheMaxSize()
}
