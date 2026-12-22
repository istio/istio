// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package install

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/cni/pkg/constants"
	"istio.io/istio/cni/pkg/util"
	testutils "istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/file"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

func TestPluginEqual(t *testing.T) {
	base := map[string]any{"type": "istio-cni", "plugin_log_level": "debug"}
	sameButVersion := map[string]any{"type": "istio-cni", "plugin_log_level": "debug", "cniVersion": "0.3.1"}
	different := map[string]any{"type": "istio-cni", "plugin_log_level": "info"}

	if !pluginEqual(base, sameButVersion) {
		t.Errorf("expected equal ignoring cniVersion")
	}
	if pluginEqual(base, different) {
		t.Errorf("expected not equal when a field differs")
	}
	// inputs must not be mutated
	if _, ok := sameButVersion["cniVersion"]; !ok {
		t.Errorf("pluginEqual must not mutate its inputs")
	}
}

func TestCheckInstall(t *testing.T) {
	cases := []struct {
		name                        string
		expectedFailure             bool
		expectedErrSubstr           string
		cniConfigFilename           string
		cniConfName                 string
		chainedCNIPlugin            bool
		existingConfFiles           map[string]string // {srcFilename: targetFilename, ...}
		ambientEnabled              bool
		istioOwnedCNIConfig         bool
		istioOwnedCNIConfigFilename string
	}{
		{
			name:              "preempted config",
			expectedFailure:   true,
			cniConfigFilename: "list.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"bridge.conf": "bridge.conf", "list.conflist.golden": "list.conflist"},
		},
		{
			name:              "intentional preempted config invalid",
			expectedFailure:   true,
			cniConfigFilename: "invalid-arr.conflist",
			cniConfName:       "invalid-arr.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"bridge.conf": "bridge.conf", "invalid-arr.conflist": "invalid-arr.conflist"},
		},
		{
			name:                "intentional preempted config, missing istio owned config",
			expectedFailure:     true,
			cniConfigFilename:   "list.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			existingConfFiles:   map[string]string{"bridge.conf": "bridge.conf", "list.conflist.golden": "list.conflist"},
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
		},
		{
			name:              "intentional preempted config",
			cniConfigFilename: "list.conflist",
			cniConfName:       "list.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"bridge.conf": "bridge.conf", "list.conflist.golden": "list.conflist"},
		},
		{
			name:              "CNI config file removed",
			expectedFailure:   true,
			cniConfigFilename: "file-removed.conflist",
		},
		{
			name:                "istio-cni config removed from CNI config file - istio owned config",
			expectedFailure:     true,
			cniConfigFilename:   "02-istio-conf.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles:   map[string]string{"list.conflist": "02-istio-conf.conflist"},
		},
		{
			name:              "istio-cni config removed from CNI config file",
			expectedFailure:   true,
			cniConfigFilename: "list.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"list.conflist": "list.conflist"},
		},
		{
			name:                "chained CNI plugin - istio owned",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned.conflist.golden": "02-istio-conf.conflist",
				"list-no-istio.conflist":      "list.conflist",
			},
		},
		{
			name:                        "existing chained CNI plugin custom config name- istio owned",
			cniConfigFilename:           "01-istio-conf.conflist",
			cniConfName:                 "list.conflist",
			chainedCNIPlugin:            true,
			ambientEnabled:              true,
			istioOwnedCNIConfig:         true,
			istioOwnedCNIConfigFilename: "01-istio-conf.conflist",
			existingConfFiles: map[string]string{
				"istio-owned.conflist.golden": "01-istio-conf.conflist",
				"list-no-istio.conflist":      "list.conflist",
			},
		},
		{
			name:                        "chained CNI plugin custom config name - istio owned",
			cniConfigFilename:           "list.conflist",
			chainedCNIPlugin:            true,
			ambientEnabled:              true,
			istioOwnedCNIConfig:         true,
			istioOwnedCNIConfigFilename: "01-istio-conf.conflist",
			existingConfFiles:           map[string]string{"list.conflist.golden": "list.conflist"},
			expectedFailure:             true,
		},
		{
			name:                "istio owned - extra plugin in istio-owned config",
			expectedFailure:     true,
			expectedErrSubstr:   "is not current",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned.conflist.golden": "02-istio-conf.conflist",
				"single-bridge.conflist":      "list.conflist",
			},
		},
		{
			name:                "istio owned - primary plugin body drift",
			expectedFailure:     true,
			expectedErrSubstr:   "is not current",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned.conflist.golden": "02-istio-conf.conflist",
				"list-primary-drift.conflist": "list.conflist",
			},
		},
		{
			name:                "istio owned - primary contains istio-cni",
			expectedFailure:     true,
			expectedErrSubstr:   "contains an istio-cni plugin",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned.conflist.golden": "02-istio-conf.conflist",
				"list-with-istio.conflist":    "list.conflist",
			},
		},
		{
			name:                "istio owned - istio-cni body drift in owned file",
			expectedFailure:     true,
			expectedErrSubstr:   "istio-cni plugin contents differ",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned-drift.conflist": "02-istio-conf.conflist",
				"list-no-istio.conflist":     "list.conflist",
			},
		},
		{
			name:                "istio owned - primary plugin missing from owned file",
			expectedFailure:     true,
			expectedErrSubstr:   "is not current",
			cniConfigFilename:   "02-istio-conf.conflist",
			cniConfName:         "list.conflist",
			chainedCNIPlugin:    true,
			ambientEnabled:      true,
			istioOwnedCNIConfig: true,
			existingConfFiles: map[string]string{
				"istio-owned-missing-plugin.conflist": "02-istio-conf.conflist",
				"list-no-istio.conflist":              "list.conflist",
			},
		},
		{
			name:              "chained CNI plugin",
			cniConfigFilename: "list.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"list.conflist.golden": "list.conflist"},
		},
		{
			name:              "standalone CNI plugin istio-cni config not in CNI config file",
			expectedFailure:   true,
			cniConfigFilename: "bridge.conf",
			existingConfFiles: map[string]string{"bridge.conf": "bridge.conf"},
		},
		{
			name:              "standalone CNI plugin",
			cniConfigFilename: "istio-cni.conf",
			existingConfFiles: map[string]string{"istio-cni.conf": "istio-cni.conf"},
		},
		{
			name:              "chained CNI plugin - istio-cni body drift",
			expectedFailure:   true,
			cniConfigFilename: "list.conflist",
			chainedCNIPlugin:  true,
			existingConfFiles: map[string]string{"list-istio-drift.conflist": "list.conflist"},
		},
		{
			name:              "standalone CNI plugin - istio-cni body drift",
			expectedFailure:   true,
			cniConfigFilename: "istio-cni-drift.conf",
			existingConfFiles: map[string]string{"istio-cni-drift.conf": "istio-cni-drift.conf"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Create temp directory for files
			tempDir := t.TempDir()

			// Create existing config files if specified in test case
			for srcFilename, targetFilename := range c.existingConfFiles {
				if err := file.AtomicCopy(filepath.Join("testdata", srcFilename), tempDir, targetFilename); err != nil {
					t.Fatal(err)
				}
			}

			if c.istioOwnedCNIConfig && len(c.istioOwnedCNIConfigFilename) == 0 {
				c.istioOwnedCNIConfigFilename = "02-istio-conf.conflist"
			}

			cfg := &config.InstallConfig{
				MountedCNINetDir:            tempDir,
				CNIConfName:                 c.cniConfName,
				ChainedCNIPlugin:            c.chainedCNIPlugin,
				AmbientEnabled:              c.ambientEnabled,
				IstioOwnedCNIConfig:         c.istioOwnedCNIConfig,
				IstioOwnedCNIConfigFilename: c.istioOwnedCNIConfigFilename,
				PluginLogLevel:              "debug",
				CNIAgentRunDir:              "/path/to/kubeconfig",
				PodNamespace:                "my-namespace",
			}
			err := checkValidCNIConfig(cfg, filepath.Join(tempDir, c.cniConfigFilename))
			if (c.expectedFailure && err == nil) || (!c.expectedFailure && err != nil) {
				t.Fatalf("expected failure: %t, got %v", c.expectedFailure, err)
			}
			if c.expectedErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), c.expectedErrSubstr) {
					t.Fatalf("expected error containing %q, got %v", c.expectedErrSubstr, err)
				}
			}
		})
	}
}

func TestSleepCheckInstall(t *testing.T) {
	cases := []struct {
		name                        string
		chainedCNIPlugin            bool
		cniConfigFilename           string
		cniConfName                 string
		invalidConfigFilename       string
		validConfigFilename         string
		saFilename                  string
		saNewFilename               string
		ambientEnabled              bool
		istioOwnedCNIConfig         bool
		istioOwnedCNIConfigFilename string
	}{
		{
			name:                  "chained CNI plugin",
			chainedCNIPlugin:      true,
			cniConfigFilename:     "plugins.conflist",
			invalidConfigFilename: "list.conflist",
			validConfigFilename:   "list.conflist.golden",
			saFilename:            "token-foo",
		},
		{
			name:                  "chained CNI plugin - istio owned",
			chainedCNIPlugin:      true,
			ambientEnabled:        true,
			istioOwnedCNIConfig:   true,
			cniConfigFilename:     "02-istio-conf.conflist",
			cniConfName:           "list.conflist",
			invalidConfigFilename: "list.conflist",
			validConfigFilename:   "istio-owned.conflist.golden",
			saFilename:            "token-foo",
		},
		{
			name:                "standalone CNI plugin",
			cniConfigFilename:   "istio-cni.conf",
			validConfigFilename: "istio-cni.conf",
			saFilename:          "token-foo",
			saNewFilename:       "token-bar",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Create temp directory for files
			tempDir := t.TempDir()

			// Initialize parameters
			ctx := t.Context()

			if c.istioOwnedCNIConfig && len(c.istioOwnedCNIConfigFilename) == 0 {
				c.istioOwnedCNIConfigFilename = "02-istio-conf.conflist"
			}

			cniConfName := c.cniConfigFilename
			if len(c.cniConfName) > 0 {
				cniConfName = c.cniConfName
			}

			cfg := &config.InstallConfig{
				MountedCNINetDir:            tempDir,
				ChainedCNIPlugin:            c.chainedCNIPlugin,
				AmbientEnabled:              c.ambientEnabled,
				IstioOwnedCNIConfig:         c.istioOwnedCNIConfig,
				IstioOwnedCNIConfigFilename: c.istioOwnedCNIConfigFilename,
				CNIConfName:                 cniConfName,
				PluginLogLevel:              "debug",
				CNIAgentRunDir:              "/path/to/kubeconfig",
				PodNamespace:                "my-namespace",
			}
			cniConfigFilepath := filepath.Join(tempDir, c.cniConfigFilename)
			isReady := &atomic.Value{}
			setNotReady(isReady)
			in := NewInstaller(cfg, isReady)
			in.cniConfigFilepath = cniConfigFilepath

			if err := file.AtomicCopy(filepath.Join("testdata", c.saFilename), tempDir, c.saFilename); err != nil {
				t.Fatal(err)
			}

			if len(c.invalidConfigFilename) > 0 {
				// Copy an invalid config file into tempDir
				if err := file.AtomicCopy(filepath.Join("testdata", c.invalidConfigFilename), tempDir, c.cniConfigFilename); err != nil {
					t.Fatal(err)
				}
			}

			t.Log("Expecting an invalid configuration log:")
			err := in.sleepWatchInstall(ctx, sets.String{})
			if err != nil {
				t.Fatalf("error should be nil due to invalid config, got: %v", err)
			}
			assert.Equal(t, isReady.Load(), false)

			if len(c.invalidConfigFilename) > 0 {
				if err := os.Remove(cniConfigFilepath); err != nil {
					t.Fatal(err)
				}
			}

			// Copy a valid config file into tempDir
			if err := file.AtomicCopy(filepath.Join("testdata", c.validConfigFilename), tempDir, c.cniConfigFilename); err != nil {
				t.Fatal(err)
			}

			// For istio-owned cases, copy the primary config file
			if c.istioOwnedCNIConfig && len(c.cniConfName) > 0 && c.cniConfName != c.cniConfigFilename {
				if err := file.AtomicCopy(filepath.Join("testdata", "list-no-istio.conflist"), tempDir, c.cniConfName); err != nil {
					t.Fatal(err)
				}
			}

			// sleepWatchInstall should detect a valid configuration, become ready, and wait
			// indefinitely for a file modification.
			errChan := make(chan error, 1)
			runAndWaitForReady := func() {
				t.Helper()
				go func() {
					errChan <- in.sleepWatchInstall(ctx, sets.String{})
				}()

				retry.UntilOrFail(t, func() bool {
					select {
					case err := <-errChan:
						if err == nil {
							t.Fatal("invalid configuration detected")
						}
						t.Fatal(err)
					default:
					}
					return isReady.Load().(bool)
				}, retry.Timeout(5*time.Second), retry.Message("waiting for isReady to be set to true"))
			}
			runAndWaitForReady()

			// Change SA token
			if len(c.saNewFilename) > 0 {
				t.Log("Expecting detect changes to the SA token")
				if err := file.AtomicCopy(filepath.Join("testdata", c.saNewFilename), tempDir, c.saFilename); err != nil {
					t.Fatal(err)
				}

				select {
				case err := <-errChan:
					if err != nil {
						// A change in SA token should return nil
						t.Fatal(err)
					}
					assert.Equal(t, isReady.Load(), false)
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for invalid configuration to be detected")
				}

				// Revert valid SA
				if err := file.AtomicCopy(filepath.Join("testdata", c.saFilename), tempDir, c.saFilename); err != nil {
					t.Fatal(err)
				}

				runAndWaitForReady()
			}

			// Remove Istio CNI's config
			t.Log("Expecting an invalid configuration log:")
			if len(c.invalidConfigFilename) > 0 {
				if err := file.AtomicCopy(filepath.Join("testdata", c.invalidConfigFilename), tempDir, c.cniConfigFilename); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(cniConfigFilepath); err != nil {
					t.Fatal(err)
				}
			}

			select {
			case err := <-errChan:
				if err != nil {
					// An invalid configuration should return nil
					// Either an invalid config did not return nil (which is an issue) or an unexpected error occurred
					t.Fatal(err)
				}
				assert.Equal(t, isReady.Load(), false)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for invalid configuration to be detected")
			}
		})
	}
}

func TestCleanup(t *testing.T) {
	cases := []struct {
		name                   string
		expectedFailure        bool
		chainedCNIPlugin       bool
		configFilename         string
		existingConfigFilename string
		expectedConfigFilename string
		istioOwnedCNIConfig    bool
	}{
		{
			name:                   "chained CNI plugin",
			chainedCNIPlugin:       true,
			configFilename:         "list.conflist",
			existingConfigFilename: "list-with-istio.conflist",
			expectedConfigFilename: "list-no-istio.conflist",
		},
		{
			name:                   "standalone CNI plugin",
			configFilename:         "istio-cni.conf",
			existingConfigFilename: "istio-cni.conf",
		},
		{
			name:                   "istio owned CNI config",
			chainedCNIPlugin:       true,
			configFilename:         "istio-owned.conflist.golden",
			existingConfigFilename: "istio-owned.conflist.golden",
			istioOwnedCNIConfig:    true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Create temp directory for files
			cniNetDir := t.TempDir()
			cniBinDir := t.TempDir()

			// Create existing config file if specified in test case
			cniConfigFilePath := filepath.Join(cniNetDir, c.configFilename)
			if err := file.AtomicCopy(filepath.Join("testdata", c.existingConfigFilename), cniNetDir, c.configFilename); err != nil {
				t.Fatal(err)
			}

			// Create existing binary files
			if err := os.WriteFile(filepath.Join(cniBinDir, "istio-cni"), []byte{1, 2, 3}, 0o755); err != nil {
				t.Fatal(err)
			}

			// Create kubeconfig
			kubeConfigFilePath := filepath.Join(cniNetDir, "kubeconfig")
			if err := os.WriteFile(kubeConfigFilePath, []byte{1, 2, 3}, 0o755); err != nil {
				t.Fatal(err)
			}

			cfg := &config.InstallConfig{
				MountedCNINetDir:            cniNetDir,
				ChainedCNIPlugin:            c.chainedCNIPlugin,
				CNIBinTargetDirs:            []string{cniBinDir},
				IstioOwnedCNIConfig:         c.istioOwnedCNIConfig,
				IstioOwnedCNIConfigFilename: c.configFilename,
			}

			isReady := &atomic.Value{}
			isReady.Store(false)
			installer := NewInstaller(cfg, isReady)
			installer.cniConfigFilepath = cniConfigFilePath
			installer.kubeconfigFilepath = kubeConfigFilePath
			err := installer.Cleanup()
			if (c.expectedFailure && err == nil) || (!c.expectedFailure && err != nil) {
				t.Fatalf("expected failure: %t, got %v", c.expectedFailure, err)
			}

			// check if conf file is deleted/conflist file is updated
			if c.chainedCNIPlugin && !c.istioOwnedCNIConfig {
				resultConfig := testutils.ReadFile(t, cniConfigFilePath)

				goldenFilepath := filepath.Join("testdata", c.expectedConfigFilename)
				goldenConfig := testutils.ReadFile(t, goldenFilepath)
				testutils.CompareBytes(t, resultConfig, goldenConfig, goldenFilepath)
			} else if file.Exists(cniConfigFilePath) {
				t.Fatalf("file %s was not deleted", c.configFilename)
			}

			// check if kubeconfig is deleted
			if file.Exists(kubeConfigFilePath) {
				t.Fatal("kubeconfig was not deleted")
			}

			// check if binaries are deleted
			if file.Exists(filepath.Join(cniBinDir, "istio-cni")) {
				t.Fatalf("File %s was not deleted", "istio-cni")
			}
		})
	}
}

func TestRemoveStaleIstioOwnedConfig(t *testing.T) {
	t.Run("records the owned config name in the marker", func(t *testing.T) {
		netDir := t.TempDir()
		runDir := t.TempDir()
		cfg := &config.InstallConfig{
			MountedCNINetDir:            netDir,
			CNIAgentRunDir:              runDir,
			ChainedCNIPlugin:            true,
			AmbientEnabled:              true,
			IstioOwnedCNIConfig:         true,
			IstioOwnedCNIConfigFilename: "02-istio-cni.conflist",
		}
		if err := removeStaleIstioOwnedConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if got := readPreviousIstioOwnedMarker(cfg); got != "02-istio-cni.conflist" {
			t.Errorf("expected marker to record owned config name, got %q", got)
		}
	})

	customOwnedFilename := "01-custom.conflist"
	custom2OwnedFilename := "03-custom.conflist"
	for _, tt := range []struct {
		name                   string
		previousConfigs        []string
		marker                 bool
		toOwned                bool
		toOwnedFilename        string
		expectedMarkerContents string
		expectedConfig         string
	}{
		// pre marker, may have multiple istio configs
		{
			name:            "owned to not owned, no marker",
			previousConfigs: []string{constants.DefaultIstioOwnedCNIConfigFilename},
			toOwned:         false,
		},
		{
			name:            "custom owned to not owned, no marker",
			previousConfigs: []string{customOwnedFilename},
			toOwned:         false,
			toOwnedFilename: customOwnedFilename,
		},
		{
			name:            "owned to custom owned to not owned, no marker",
			previousConfigs: []string{constants.DefaultIstioOwnedCNIConfigFilename, customOwnedFilename},
			toOwned:         false,
			toOwnedFilename: customOwnedFilename,
		},
		{
			name:                   "not owned to owned, no marker",
			toOwned:                true,
			expectedMarkerContents: constants.DefaultIstioOwnedCNIConfigFilename,
		},
		{
			name:                   "owned to owned, no marker",
			previousConfigs:        []string{constants.DefaultIstioOwnedCNIConfigFilename},
			toOwned:                true,
			expectedMarkerContents: constants.DefaultIstioOwnedCNIConfigFilename,
			expectedConfig:         constants.DefaultIstioOwnedCNIConfigFilename,
		},
		{
			name:                   "custom owned to custom owned, no marker",
			previousConfigs:        []string{customOwnedFilename},
			toOwned:                true,
			toOwnedFilename:        customOwnedFilename,
			expectedMarkerContents: customOwnedFilename,
			expectedConfig:         customOwnedFilename,
		},
		// markers present
		{
			name:            "owned to not owned, with marker",
			previousConfigs: []string{constants.DefaultIstioOwnedCNIConfigFilename},
			marker:          true,
			toOwned:         false,
		},
		{
			name:            "custom owned to not owned, with marker",
			previousConfigs: []string{customOwnedFilename},
			marker:          true,
			toOwned:         false,
			toOwnedFilename: customOwnedFilename,
		},
		{
			name:                   "owned to owned, marker",
			previousConfigs:        []string{constants.DefaultIstioOwnedCNIConfigFilename},
			marker:                 true,
			toOwned:                true,
			expectedMarkerContents: constants.DefaultIstioOwnedCNIConfigFilename,
			expectedConfig:         constants.DefaultIstioOwnedCNIConfigFilename,
		},
		{
			name:                   "custom owned to custom owned, marker",
			previousConfigs:        []string{customOwnedFilename},
			marker:                 true,
			toOwned:                true,
			toOwnedFilename:        customOwnedFilename,
			expectedMarkerContents: customOwnedFilename,
			expectedConfig:         customOwnedFilename,
		},
		{
			name:                   "custom owned to another custom owned, marker",
			previousConfigs:        []string{customOwnedFilename},
			marker:                 true,
			toOwned:                true,
			toOwnedFilename:        custom2OwnedFilename,
			expectedMarkerContents: custom2OwnedFilename,
		},
		// mixed sequence
		{
			name:            "owned to custom owned to not owned, with marker",
			previousConfigs: []string{constants.DefaultIstioOwnedCNIConfigFilename, customOwnedFilename},
			marker:          true,
			toOwned:         false,
			toOwnedFilename: customOwnedFilename,
		},
		{
			name:                   "owned to custom owned to custom owned, no marker",
			previousConfigs:        []string{constants.DefaultIstioOwnedCNIConfigFilename, customOwnedFilename},
			toOwned:                true,
			toOwnedFilename:        customOwnedFilename,
			expectedMarkerContents: customOwnedFilename,
			expectedConfig:         customOwnedFilename,
		},
		{
			name:                   "owned to custom owned to custom owned, marker",
			previousConfigs:        []string{constants.DefaultIstioOwnedCNIConfigFilename, customOwnedFilename},
			marker:                 true,
			toOwned:                true,
			toOwnedFilename:        customOwnedFilename,
			expectedMarkerContents: customOwnedFilename,
			expectedConfig:         customOwnedFilename,
		},
		{
			name:                   "custom owned to owned to custom owned, marker custom",
			previousConfigs:        []string{customOwnedFilename, constants.DefaultIstioOwnedCNIConfigFilename},
			marker:                 true,
			toOwned:                true,
			toOwnedFilename:        customOwnedFilename,
			expectedMarkerContents: customOwnedFilename,
			expectedConfig:         customOwnedFilename,
		},
		// cannot handle
		{
			name:                   "custom to owned, no marker",
			previousConfigs:        []string{customOwnedFilename},
			toOwned:                true,
			expectedMarkerContents: constants.DefaultIstioOwnedCNIConfigFilename,
			expectedConfig:         customOwnedFilename,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			netDir := t.TempDir()
			runDir := t.TempDir()

			cfg := &config.InstallConfig{
				MountedCNINetDir:            netDir,
				CNIAgentRunDir:              runDir,
				ChainedCNIPlugin:            true,
				AmbientEnabled:              true,
				IstioOwnedCNIConfig:         tt.toOwned,
				IstioOwnedCNIConfigFilename: tt.toOwnedFilename,
			}

			if len(tt.previousConfigs) > 0 {
				for _, c := range tt.previousConfigs {
					cpath := filepath.Join(netDir, c)
					if err := os.WriteFile(cpath, []byte("{}"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if tt.marker {
					if err := writePreviousIstioOwnedMarker(cfg, tt.previousConfigs[0]); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := removeStaleIstioOwnedConfig(cfg); err != nil {
				t.Fatal(err)
			}

			// check files in netDir
			entries, err := os.ReadDir(netDir)
			if err != nil {
				t.Fatal(err)
			}
			// the marker lives in the net dir too, but is checked separately below
			actualFiles := slices.FilterInPlace(slices.Map(entries, os.DirEntry.Name), func(n string) bool {
				return n != constants.IstioOwnedPreviousConfigFilename
			})
			expectedFiles := []string{}
			if tt.expectedConfig != "" {
				expectedFiles = []string{tt.expectedConfig}
			}

			if a, e := actualFiles, expectedFiles; !slices.Equal(a, e) {
				t.Errorf("expected configs %v, got %v", e, a)
			}

			// check marker + contents
			if a, e := readPreviousIstioOwnedMarker(cfg), tt.expectedMarkerContents; a != e {
				t.Errorf("expected marker to record %q, got %q", e, a)
			}
		})
	}
}

func TestWritePreviousIstioOwnedMarkerOnlyWhenChanged(t *testing.T) {
	cfg := &config.InstallConfig{MountedCNINetDir: t.TempDir()}
	path := previousIstioOwnedMarkerPath(cfg)

	if err := writePreviousIstioOwnedMarker(cfg, "02-istio-cni.conflist"); err != nil {
		t.Fatal(err)
	}

	// Backdate the file so a rewrite would be visible as a newer modification time.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	if err := writePreviousIstioOwnedMarker(cfg, "02-istio-cni.conflist"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) {
		t.Errorf("marker was rewritten although unchanged: modtime %v, expected %v", info.ModTime(), old)
	}

	if err := writePreviousIstioOwnedMarker(cfg, "01-custom.conflist"); err != nil {
		t.Fatal(err)
	}
	if got := readPreviousIstioOwnedMarker(cfg); got != "01-custom.conflist" {
		t.Errorf("expected marker to be updated, got %q", got)
	}
	if info, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Equal(old) {
		t.Error("marker was not rewritten although changed")
	}
}

func TestBinDirMissingChainPlugins(t *testing.T) {
	const chain = `{"cniVersion":"0.3.1","name":"k8s-pod-network","plugins":[` +
		`{"type":"flannel"},{"type":"portmap"},{"type":"istio-cni"}]}`
	cases := []struct {
		name    string
		chained bool
		binDir  []string
		want    []string
	}{
		{name: "primary plugins present", chained: true, binDir: []string{"flannel", "portmap", "istio-cni"}},
		{name: "one primary plugin present", chained: true, binDir: []string{"portmap", "istio-cni"}},
		{name: "only istio-cni present", chained: true, binDir: []string{"istio-cni"}, want: []string{"flannel", "portmap"}},
		{name: "not chained", chained: false, binDir: []string{"istio-cni"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			netDir := t.TempDir()
			binDir := t.TempDir()
			cfgPath := filepath.Join(netDir, "10-flannel.conflist")
			if err := os.WriteFile(cfgPath, []byte(chain), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, b := range c.binDir {
				if err := os.WriteFile(filepath.Join(binDir, b), nil, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.InstallConfig{ChainedCNIPlugin: c.chained, CNIBinTargetDirs: []string{binDir}}
			assert.Equal(t, binDirMissingChainPlugins(cfg, cfgPath), c.want)
		})
	}
}

func TestInstallAllKeepsIstioOwnedNetworkName(t *testing.T) {
	dir := t.TempDir()
	saDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(saDir, "token"), []byte("token"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.InstallConfig{
		MountedCNINetDir:            dir,
		CNIConfName:                 "bridge.conf",
		ChainedCNIPlugin:            true,
		AmbientEnabled:              true,
		IstioOwnedCNIConfig:         true,
		IstioOwnedCNIConfigFilename: "02-istio-conf.conflist",
		CNIBinSourceDir:             t.TempDir(),
		CNIAgentRunDir:              t.TempDir(),
		K8sServiceHost:              "10.0.0.1",
		K8sServicePort:              "443",
		K8sServiceAccountPath:       saDir,
		SkipTLSVerify:               true,
		KubeconfigMode:              0o600,
		PluginLogLevel:              "debug",
	}
	if err := file.AtomicCopy(filepath.Join("testdata", "bridge.conf"), dir, "bridge.conf"); err != nil {
		t.Fatal(err)
	}
	// Owned config written by an older release, which named the list k8s-pod-network.
	ownedPath := filepath.Join(dir, cfg.IstioOwnedCNIConfigFilename)
	owned := `{"cniVersion":"0.3.1","name":"k8s-pod-network","plugins":[{"type":"bridge"},{"type":"istio-cni"}]}`
	if err := os.WriteFile(ownedPath, []byte(owned), 0o644); err != nil {
		t.Fatal(err)
	}

	in := NewInstaller(cfg, &atomic.Value{})
	in.cniConfigFilepath = ownedPath
	if _, err := in.installAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	written, err := util.ReadCNIConfigMap(ownedPath)
	assert.NoError(t, err)
	assert.Equal(t, written["name"], any("k8s-pod-network"))
	// Otherwise sleepWatchInstall would keep rewriting the config.
	assert.NoError(t, checkValidCNIConfig(cfg, ownedPath))
}

func TestSleepWatchInstallStaleKubeconfig(t *testing.T) {
	netDir := t.TempDir()
	saDir := t.TempDir()
	runDir := t.TempDir()
	cfg := &config.InstallConfig{
		MountedCNINetDir:      netDir,
		CNIConfName:           "istio-cni.conf",
		PluginLogLevel:        "debug",
		CNIAgentRunDir:        runDir,
		PodNamespace:          "my-namespace",
		K8sServiceHost:        "1.2.3.4",
		K8sServicePort:        "443",
		K8sServiceAccountPath: saDir,
		SkipTLSVerify:         true,
		KubeconfigMode:        0o600,
	}
	cniConfigFilepath := filepath.Join(netDir, "istio-cni.conf")
	golden, err := os.ReadFile(filepath.Join("testdata", "istio-cni.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cniConfigFilepath, []byte(strings.ReplaceAll(string(golden), "/path/to/kubeconfig", runDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(saDir, "token"), []byte("old-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeKubeConfigFile(cfg); err != nil {
		t.Fatal(err)
	}

	isReady := &atomic.Value{}
	setNotReady(isReady)
	in := NewInstaller(cfg, isReady)
	in.cniConfigFilepath = cniConfigFilepath

	run := func(ctx context.Context) chan error {
		errChan := make(chan error, 1)
		go func() { errChan <- in.sleepWatchInstall(ctx, sets.String{}) }()
		return errChan
	}

	// Control: with a current kubeconfig the watcher blocks.
	ctx, cancel := context.WithCancel(t.Context())
	errChan := run(ctx)
	retry.UntilOrFail(t, func() bool { return isReady.Load().(bool) }, retry.Timeout(5*time.Second))
	select {
	case err := <-errChan:
		t.Fatalf("expected sleepWatchInstall to block, got %v", err)
	default:
	}
	cancel()
	<-errChan

	// The token rotates while no watcher is open: no event will ever be delivered for it.
	if err := os.WriteFile(filepath.Join(saDir, "token"), []byte("new-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-run(t.Context()):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sleepWatchInstall did not yield for a stale kubeconfig token")
	}
	assert.Equal(t, isReady.Load(), false)
}

func TestThrottleDoesNotAccumulateDebt(t *testing.T) {
	th := newInstallationThrottle(&Installer{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 5 {
		th.Throttle(ctx)
	}
	if d := th.limiter.Reserve().Delay(); d > 5*time.Second {
		t.Fatalf("throttle accumulated debt: next delay %v", d)
	}
}

func TestThrottleDetectsSustainedStorm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		th := newInstallationThrottle(&Installer{})
		for range 20 {
			th.Throttle(t.Context())
		}
		assert.Equal(t, th.hits > 5, true)

		time.Sleep(time.Minute)
		th.Throttle(t.Context())
		assert.Equal(t, th.hits, 0)
	})
}
