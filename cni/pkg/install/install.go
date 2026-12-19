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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/cni/pkg/constants"
	"istio.io/istio/cni/pkg/scopes"
	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/file"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/sleep"
	"istio.io/istio/pkg/util/sets"
)

var installLog = scopes.CNIAgent

type Installer struct {
	cfg                *config.InstallConfig
	isReady            *atomic.Value
	kubeconfigFilepath string
	cniConfigFilepath  string
}

// NewInstaller returns an instance of Installer with the given config
func NewInstaller(cfg *config.InstallConfig, isReady *atomic.Value) *Installer {
	cfg.CNIConfNameDetected = cfg.CNIConfName == ""
	return &Installer{
		cfg:                cfg,
		kubeconfigFilepath: filepath.Join(cfg.CNIAgentRunDir, constants.CNIPluginKubeconfName),
		isReady:            isReady,
	}
}

// previousIstioOwnedMarkerPath returns the path of the marker file recording the
// name of the istio-owned CNI config that was last written. It lives in the shared CNI
// net dir.
func previousIstioOwnedMarkerPath(cfg *config.InstallConfig) string {
	return filepath.Join(cfg.MountedCNINetDir, constants.IstioOwnedPreviousConfigFilename)
}

// readPreviousIstioOwnedMarker returns the istio-owned config name recorded in the
// marker file, or "" if the marker is absent or unreadable.
func readPreviousIstioOwnedMarker(cfg *config.InstallConfig) string {
	b, err := os.ReadFile(previousIstioOwnedMarkerPath(cfg))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// writePreviousIstioOwnedMarker records name as the istio-owned config that was last written.
// The marker lives in the shared CNI net dir, so it is only written when it has changed.
func writePreviousIstioOwnedMarker(cfg *config.InstallConfig, name string) error {
	if readPreviousIstioOwnedMarker(cfg) == name {
		return nil
	}
	return file.AtomicWrite(previousIstioOwnedMarkerPath(cfg), []byte(name), 0o644)
}

// removePreviousIstioOwnedMarker deletes the marker file.
func removePreviousIstioOwnedMarker(cfg *config.InstallConfig) error {
	if err := os.Remove(previousIstioOwnedMarkerPath(cfg)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// staleIstioOwnedNames returns the istio-owned CNI config filenames that are not the one
// istio should own now, and the name of the one it should own ("" if none).
// Stale files must be ignored during config discovery so they aren't mistaken for the
// primary CNI config (a leftover file sorts to a high priority).
func staleIstioOwnedNames(cfg *config.InstallConfig) (sets.String, string) {
	previousNames := sets.New(constants.DefaultIstioOwnedCNIConfigFilename)

	currentName := ""
	if useIstioOwnedCNIConfig(cfg) {
		currentName = cfg.IstioOwnedCNIConfigFilename
		if currentName == "" {
			currentName = constants.DefaultIstioOwnedCNIConfigFilename
		}
	} else if cfg.IstioOwnedCNIConfigFilename != "" {
		previousNames.Insert(cfg.IstioOwnedCNIConfigFilename)
	}

	if previousName := readPreviousIstioOwnedMarker(cfg); previousName != "" {
		previousNames.Insert(previousName)
	}
	previousNames.Delete(currentName)
	return previousNames, currentName
}

// removeStaleIstioOwnedConfig removes an istio-owned CNI config file that is no longer
// the one istio should own. It must run after the current CNI config has been written
// (or validated) so the node is never left without the istio-cni plugin configured.
// Until then, config discovery ignores the stale files (see staleIstioOwnedNames).
func removeStaleIstioOwnedConfig(cfg *config.InstallConfig) error {
	stale, currentName := staleIstioOwnedNames(cfg)
	for p := range stale {
		if err := removeIstioOwnedFile(cfg, p); err != nil {
			return err
		}
	}

	// Keep the marker in sync with what istio owns now.
	if currentName != "" {
		// best effort write
		_ = writePreviousIstioOwnedMarker(cfg, currentName)
		return nil
	}
	return removePreviousIstioOwnedMarker(cfg)
}

// removeIstioCNIFromCopies strips istio-cni from any remaining CNI config that still lists it.
// Another CNI chaining in front of ours (e.g. Antrea writes 05-antrea.conflist from our
// istio-owned config) keeps istio-cni after our own file is gone, and the runtime then calls
// a plugin whose binary is about to be removed.
func removeIstioCNIFromCopies(cfg *config.InstallConfig) {
	names, err := getConfigFilenames(cfg.MountedCNINetDir, nil)
	if err != nil {
		return
	}
	for _, name := range names {
		path := filepath.Join(cfg.MountedCNINetDir, name)
		if err := removeIstioCNIFromPrimary(path, cfg.CNIConfFileMode()); err != nil {
			installLog.Warnf("failed to remove istio-cni plugin from CNI config %s: %v", path, err)
		}
	}
}

// removeIstioOwnedFile removes a named CNI config file from the shared CNI net dir if present.
func removeIstioOwnedFile(cfg *config.InstallConfig, name string) error {
	path := filepath.Join(cfg.MountedCNINetDir, name)
	if !file.Exists(path) {
		return nil
	}
	installLog.Infof("removing stale istio-owned CNI config from a previous istio-owned run: %s", path)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (in *Installer) installAll(ctx context.Context) (sets.String, error) {
	// Install binaries
	// Currently we _always_ do this, since the binaries do not live in a shared location
	// and we harm no one by doing so.
	copiedFiles, err := copyBinaries(in.cfg.CNIBinSourceDir, in.cfg.CNIBinTargetDirs)
	if err != nil {
		if strings.Contains(err.Error(), "read-only file system") {
			log.Warnf("hint: some Kubernetes environments require customization of the CNI directory." +
				" Ensure you properly set global.platform=<name> during installation")
		}
		cniInstalls.With(resultLabel.Value(resultCopyBinariesFailure)).Increment()
		return copiedFiles, fmt.Errorf("copy binaries: %v", err)
	}

	// Write kubeconfig with our current service account token as the contents, to the Istio agent rundir.
	// We do not write this to the common/shared CNI config dir, because it's not CNI config, we do not
	// need to watch it, and writing non-shared stuff to that location creates churn for other node agents.
	// Only our plugin consumes this kubeconfig, and it resides in our owned rundir on the host node,
	// so we are good to simply write it out if our watched svcacct token changes.
	if err := writeKubeConfigFile(in.cfg); err != nil {
		cniInstalls.With(resultLabel.Value(resultCreateKubeConfigFailure)).Increment()
		return copiedFiles, fmt.Errorf("write kubeconfig: %v", err)
	}

	// Install CNI netdir config (if needed) - we write/update this in the shared node CNI netdir,
	// which may be watched by other CNIs, and so we don't want to trigger writes to this file
	// unless it's missing or the contents are not what we expect.
	if err := checkValidCNIConfig(in.cfg, in.cniConfigFilepath); err != nil {
		installLog.Infof("configuration requires updates, (re)writing CNI config file: %v", err)
		cfgPath, err := createCNIConfigFile(ctx, in.cfg)
		if err != nil {
			cniInstalls.With(resultLabel.Value(resultCreateCNIConfigFailure)).Increment()
			return copiedFiles, fmt.Errorf("create CNI config file: %v", err)
		}
		in.cniConfigFilepath = cfgPath
	} else {
		installLog.Infof("valid Istio config present in node-level CNI file %s, not modifying", in.cniConfigFilepath)
	}

	if missing := binDirMissingChainPlugins(in.cfg, in.cniConfigFilepath); len(missing) > 0 {
		installLog.Warnf("cniBinDir has none of the chain's other plugins %v; if pods fail with "+
			"\"failed to find plugin istio-cni\", set cniBinDir or global.platform to the runtime's CNI bin dir", missing)
	}

	// Only remove stale istio-owned config once the current config is in place.
	if err := removeStaleIstioOwnedConfig(in.cfg); err != nil {
		return copiedFiles, fmt.Errorf("remove stale istio-owned CNI config: %v", err)
	}

	return copiedFiles, nil
}

// binDirMissingChainPlugins returns the other plugins in the chain when none of them are in our bin dir.
// The runtime must find those plugins somewhere it searches, so their absence usually means
// cniBinDir is not a dir the runtime searches and istio-cni will not be found either.
func binDirMissingChainPlugins(cfg *config.InstallConfig, cniConfigFilepath string) []string {
	if !cfg.ChainedCNIPlugin || cniConfigFilepath == "" {
		return nil
	}
	cniConfigMap, err := util.ReadCNIConfigMap(cniConfigFilepath)
	if err != nil {
		return nil
	}
	plugins, err := util.GetPlugins(cniConfigMap)
	if err != nil {
		return nil
	}
	var others []string
	for _, rawPlugin := range plugins {
		plugin, err := util.GetPlugin(rawPlugin)
		if err != nil {
			continue
		}
		pluginType, _ := plugin["type"].(string)
		if pluginType == "" || pluginType == "istio-cni" {
			continue
		}
		for _, dir := range cfg.CNIBinTargetDirs {
			if file.Exists(filepath.Join(dir, pluginType)) {
				return nil
			}
		}
		others = append(others, pluginType)
	}
	return others
}

// Run starts the installation process, verifies the configuration, then sleeps.
// If the configuration is invalid, a full redeployment of config, binaries, and svcAcct credentials to the
// shared node CNI dir will be attempted.
//
// If changes occurred but the config is still valid, only the binaries and (optionally) svcAcct credentials
// will be redeployed.
func (in *Installer) Run(ctx context.Context) error {
	installedBins, err := in.installAll(ctx)
	if err != nil {
		return err
	}
	installLog.Info("initial installation complete, start watching for re-installation")
	throttle := newInstallationThrottle(in)
	for {
		throttle.Throttle(ctx)
		// if sleepWatchInstall yields without error, that means the config might have been modified in some fashion.
		// so we rerun `install`, which will update the modified config if it has fallen out of sync with
		// our desired state
		err := in.sleepWatchInstall(ctx, installedBins)
		if err != nil {
			installLog.Errorf("error watching node CNI config: %v", err)
			return err
		}
		installLog.Info("detected changes to the node-level CNI setup, checking to see if configs or binaries need redeploying")
		// We don't support (or want) to silently (re)deploy any binaries that were not in the initial "snapshot"
		// so we intentionally discard/do not update the list of installedBins on redeploys.
		if _, err := in.installAll(ctx); err != nil {
			return err
		}
		installLog.Info("Istio CNI configuration and binaries validated/reinstalled")
	}
}

// Cleanup removes Istio CNI's config, kubeconfig file, and binaries.
func (in *Installer) Cleanup() error {
	installLog.Info("cleaning up CNI installation")
	cfgErr := in.cleanupCNIConfig()
	// Another CNI chaining in front of ours (e.g. Antrea) can keep a copy that lists istio-cni,
	// in owned and non-owned mode, so sweep even if our own config could not be cleaned.
	removeIstioCNIFromCopies(in.cfg)
	if cfgErr != nil {
		// Keep the binary: a config still listing istio-cni without it fails every new sandbox.
		return cfgErr
	}

	if err := removePreviousIstioOwnedMarker(in.cfg); err != nil {
		return fmt.Errorf("failed to remove istio-owned marker file: %w", err)
	}

	if len(in.kubeconfigFilepath) > 0 && file.Exists(in.kubeconfigFilepath) {
		installLog.Infof("removing Istio CNI kubeconfig file: %s", in.kubeconfigFilepath)
		if err := os.Remove(in.kubeconfigFilepath); err != nil {
			return fmt.Errorf("failed to remove kubeconfig file %s: %w", in.kubeconfigFilepath, err)
		}
	}

	for _, targetDir := range in.cfg.CNIBinTargetDirs {
		if istioCNIBin := filepath.Join(targetDir, "istio-cni"); file.Exists(istioCNIBin) {
			installLog.Infof("removing binary: %s", istioCNIBin)
			if err := os.Remove(istioCNIBin); err != nil {
				return fmt.Errorf("failed to remove binary %s: %w", istioCNIBin, err)
			}
		}
	}
	return nil
}

// cleanupCNIConfig removes istio-cni from the primary CNI config, or removes our own config file.
func (in *Installer) cleanupCNIConfig() error {
	if len(in.cniConfigFilepath) > 0 && file.Exists(in.cniConfigFilepath) {
		if in.cfg.ChainedCNIPlugin && !in.cfg.IstioOwnedCNIConfig {
			installLog.Infof("removing Istio CNI config from CNI config file: %s", in.cniConfigFilepath)

			// Read JSON from CNI config file
			cniConfigMap, err := util.ReadCNIConfigMap(in.cniConfigFilepath)
			if err != nil {
				return fmt.Errorf("failed to read CNI config map from file %s: %w", in.cniConfigFilepath, err)
			}
			// Find Istio CNI and remove from plugin list
			plugins, err := util.GetPlugins(cniConfigMap)
			if err != nil {
				return fmt.Errorf("%s: %w", in.cniConfigFilepath, err)
			}
			idx, _, err := findIstioCNIPlugin(plugins)
			if err != nil {
				return fmt.Errorf("%s: %w", in.cniConfigFilepath, err)
			}
			if idx != -1 {
				cniConfigMap["plugins"] = append(plugins[:idx], plugins[idx+1:]...)
			}

			cniConfig, err := util.MarshalCNIConfig(cniConfigMap)
			if err != nil {
				return fmt.Errorf("failed to marshal CNI config map in file %s: %w", in.cniConfigFilepath, err)
			}
			// Preserve the existing file permissions when restoring the primary CNI config
			fileMode := in.cfg.CNIConfFileMode()
			if info, statErr := os.Stat(in.cniConfigFilepath); statErr == nil {
				fileMode = info.Mode()
			}
			if err = file.AtomicWrite(in.cniConfigFilepath, cniConfig, fileMode); err != nil {
				return fmt.Errorf("failed to write updated CNI config to file %s: %w", in.cniConfigFilepath, err)
			}
			notifyCloseWrite(in.cniConfigFilepath)
		} else {
			installLog.Infof("removing Istio CNI config file: %s", in.cniConfigFilepath)
			if err := os.Remove(in.cniConfigFilepath); err != nil {
				return fmt.Errorf("failed to remove CNI config file %s: %w", in.cniConfigFilepath, err)
			}
		}
	}
	return nil
}

// sleepWatchInstall blocks until any file change for the binaries or config are detected.
// At that point, the func yields so the caller can recheck the validity of the install.
// If an error occurs or context is canceled, the function will return an error.
func (in *Installer) sleepWatchInstall(ctx context.Context, installedBinFiles sets.String) error {
	// Watch our specific binaries, in each configured binary dir.
	// We may or may not be the only CNI plugin in play, and if we are not
	// we shouldn't fire events for binaries that are not ours.
	var binPaths []string
	for _, bindir := range in.cfg.CNIBinTargetDirs {
		for _, binary := range installedBinFiles.UnsortedList() {
			binPaths = append(binPaths, filepath.Join(bindir, binary))
		}
	}
	targets := append(
		binPaths,
		in.cfg.MountedCNINetDir,
		in.cfg.K8sServiceAccountPath,
	)
	// Create file watcher before checking for installation
	// so that no file modifications are missed while and after checking
	// note: we create a file watcher for each invocation, otherwise when we write to the directories
	// we would get infinite looping of events
	//
	// Additionally, fsnotify will lose existing watches on atomic copies (due to overwrite/rename),
	// so we have to re-watch after re-copy to make sure we always have fresh watches.
	watcher, err := util.CreateFileWatcher(targets...)
	if err != nil {
		return err
	}
	defer func() {
		setNotReady(in.isReady)
		watcher.Close()
	}()

	// Before we process whether any file events have been triggered, we must check that the file is correct
	// at this moment, and if not, yield. This is to catch other CNIs which might have mutated the file between
	// the (theoretical) window after we initially install/write, but before we actually start the filewatch.
	if err := checkValidCNIConfig(in.cfg, in.cniConfigFilepath); err != nil {
		return nil
	}

	// If a file we are watching has a change event, yield and let caller check validity
	select {
	case <-watcher.Events:
		// Something changed, and we must yield
		return nil
	case err := <-watcher.Errors:
		// We had a watch error - that's no good
		return err
	case <-ctx.Done():
		return ctx.Err()
	default:
		// Valid configuration; set isReady to true and wait for modifications before checking again
		setReady(in.isReady)
		cniInstalls.With(resultLabel.Value(resultSuccess)).Increment()
		// Pod set to "NotReady" before termination
		return watcher.Wait(ctx)
	}
}

// checkValidCNIConfig returns an error if an invalid CNI configuration is detected
// - CNIConfName is the name of the primary CNI config file which may or may not contain the Istio CNI config
// depending on whether Istio owned CNI config is enabled
// - cniConfigFilepath is the path to the CNI config file that is currently being used. This may be different
// from the primary CNI config file if using an Istio owned CNI config is enabled. The value is unset on the
// first call of checkValidCNIConfig
func checkValidCNIConfig(cfg *config.InstallConfig, cniConfigFilepath string) error {
	// filename of the primary CNI config file which may contain the Istio CNI config
	// OR filename of the Istio owned config which may contain the primary CNI config
	// and/or the Istio CNI plugin (if enabled)
	// firstCNIConfigFilename is the name of the highest priority, valid config
	stale, _ := staleIstioOwnedNames(cfg)
	cniConfigFilenames, err := getConfigFilenames(cfg.MountedCNINetDir, stale)
	if err != nil || len(cniConfigFilenames) == 0 {
		return err
	}

	istioOwned := useIstioOwnedCNIConfig(cfg)
	if istioOwned {
		if cfg.CNIConfName != "" && isMultusWrapperConfig(filepath.Join(cfg.MountedCNINetDir, cfg.CNIConfName)) {
			return fmt.Errorf("Multus wrapper %s cannot be the primary CNI config", cfg.CNIConfName)
		}
		var primaryConfigs []string
		for _, name := range cniConfigFilenames {
			if !isMultusWrapperConfig(filepath.Join(cfg.MountedCNINetDir, name)) {
				primaryConfigs = append(primaryConfigs, name)
			}
		}
		if len(primaryConfigs) == 0 {
			return fmt.Errorf("no primary CNI config found in %s", cfg.MountedCNINetDir)
		}
		cniConfigFilenames = primaryConfigs
	}
	firstCNIConfigFilename := cniConfigFilenames[0]

	secondCNIConfigFilename := ""
	if istioOwned {
		// only set the secondCNIConfigFilename if Istio owned CNI config is enabled
		// and there is a second CNI config file
		if len(cniConfigFilenames) >= 2 {
			secondCNIConfigFilename = cniConfigFilenames[1]
		}

		// if Istio owned CNI config is enabled, the first CNI config file must be the Istio owned CNI config
		if firstCNIConfigFilename != cfg.IstioOwnedCNIConfigFilename {
			// if the default or specified CNI config file doesn't exist or is not the highest priority return
			// an error

			// check the priority of the IstioOwnedCNIConfigFilename compared to the first CNI config file
			// warn if the istio owned CNI config is not the highest priority - this is undefined behavior
			if firstCNIConfigFilename < cfg.IstioOwnedCNIConfigFilename {
				log.Warnf("Istio owned CNI config %s has lower priority than %s. "+
					" This will lead to undefined behavior and potential bypass of the service mesh.",
					cfg.IstioOwnedCNIConfigFilename, firstCNIConfigFilename)
			}
			if len(cfg.CNIConfName) == 0 {
				// We found the primary CNI config file (or the highest priority config file).
				// Set the filename to the CNIConfName if it isn't set
				cfg.CNIConfName = firstCNIConfigFilename
			}
			return fmt.Errorf("istio owned CNI config does not exist or is not the highest priority. Got %s instead", firstCNIConfigFilename)
		}
		log.Debugf("istio owned CNI config is the highest priority: %s", firstCNIConfigFilename)

		// Another CNI (e.g. Antrea in chaining mode) may write a config that sorts between ours
		// and the detected primary, chained on top of our config. Follow it, as a restart would,
		// otherwise its plugins are never run.
		if cfg.CNIConfNameDetected && len(cfg.CNIConfName) > 0 &&
			secondCNIConfigFilename != "" && secondCNIConfigFilename != cfg.CNIConfName {
			previous := cfg.CNIConfName
			cfg.CNIConfName = secondCNIConfigFilename
			return fmt.Errorf("primary CNI config changed from %s to %s", previous, secondCNIConfigFilename)
		}
	}

	// filepath for the highest priority, valid config
	defaultCNIConfigFilepath := filepath.Join(cfg.MountedCNINetDir, firstCNIConfigFilename)

	// cniConfigFilepath is only set once the CNI config file has been validated or created at least once
	// so even if the CNI config file is valid, it will not be equal to the cniConfigFilepath during the
	// first call of checkValidCNIConfig and we will return an error so the cni config file can be
	// created or rewritten
	if defaultCNIConfigFilepath != cniConfigFilepath {
		log.Debugf("cniConfigFilePath mismatch: expected %s but found %s", defaultCNIConfigFilepath, cniConfigFilepath)
		// A detected CNIConfName is not an override: a config that sorts ahead of it is the one the
		// runtime uses now, so istio-cni must be written there.
		if (len(cfg.CNIConfName) > 0 && !cfg.CNIConfNameDetected) || !cfg.ChainedCNIPlugin {
			// Install was run with overridden CNI config file so don't error out on preempt check
			// Likely the only use for this is testing the script
			installLog.Warnf("CNI config file %q preempted by %q", cniConfigFilepath, defaultCNIConfigFilepath)
		} else {
			// CNIConfName is empty or was detected, so set it to the default CNI config filename
			// (the primary CNI config file)
			if istioOwned && firstCNIConfigFilename == cfg.IstioOwnedCNIConfigFilename {
				// Since the Istio owned CNI config is the highest priority, set the CNIConfigName to the config
				// with the second highest priority. We will copy the configuration in this file to create the
				// write to the Istio owned CNI config on update or creation
				cfg.CNIConfName = secondCNIConfigFilename
			} else {
				cfg.CNIConfName = firstCNIConfigFilename
			}
			return fmt.Errorf("perform initial update of highest priority config %s using existing configuration from file %s",
				defaultCNIConfigFilepath, cfg.CNIConfName)
		}
	}

	if !file.Exists(cniConfigFilepath) {
		return fmt.Errorf("CNI config file removed: %s", cniConfigFilepath)
	}

	// If the highest priority config is an istio owned config, save the name of the primary CNI config.
	// This handles the case if the CNI daemonset restarts.
	if istioOwned && len(cfg.CNIConfName) == 0 {
		cfg.CNIConfName = secondCNIConfigFilename
	}

	return validateCNIConfigContents(cfg, cniConfigFilepath, istioOwned)
}

func isMultusWrapperConfig(path string) bool {
	if !strings.HasPrefix(filepath.Base(path), "00-multus") {
		return false
	}
	conf, err := util.ReadCNIConfigMap(path)
	return err == nil && (conf["type"] == "multus-shim" || conf["type"] == "multus")
}

// pluginEqual reports whether two decoded CNI plugin maps are equivalent,
// ignoring cniVersion (which insertCNIConfig strips when chaining). It copies
// its inputs so callers' maps are left unmodified.
func pluginEqual(a, b map[string]any) bool {
	return reflect.DeepEqual(withoutCNIVersion(a), withoutCNIVersion(b))
}

func withoutCNIVersion(m map[string]any) map[string]any {
	if _, ok := m["cniVersion"]; !ok {
		return m
	}
	out := maps.Clone(m)
	delete(out, "cniVersion")
	return out
}

// validateCNIConfigContents verifies that the CNI config on disk at cniConfigFilepath contains the
// expected Istio CNI configuration. It reads files but has no side effects.
//   - For a chained plugin, the istio-cni plugin must be present in the plugin list, and when Istio
//     owns the config, every plugin from the primary CNI config must also be present.
//   - For a standalone plugin, the config itself must be the istio-cni plugin.
func validateCNIConfigContents(cfg *config.InstallConfig, cniConfigFilepath string, istioOwned bool) error {
	desiredIstioBytes, err := buildIstioCNIPlugin(cfg)
	if err != nil {
		return err
	}
	var desiredIstioPlugin map[string]any
	if err := json.Unmarshal(desiredIstioBytes, &desiredIstioPlugin); err != nil {
		return err
	}

	cniConfigMap, err := util.ReadCNIConfigMap(cniConfigFilepath)
	if err != nil {
		return err
	}

	if !cfg.ChainedCNIPlugin {
		// Standalone: the config file itself is the istio-cni plugin.
		if !pluginEqual(cniConfigMap, desiredIstioPlugin) {
			return fmt.Errorf("istio-cni CNI config file contents differ: %s", cniConfigFilepath)
		}
		return nil
	}

	plugins, err := util.GetPlugins(cniConfigMap)
	if err != nil {
		return fmt.Errorf("%s: %w", cniConfigFilepath, err)
	}

	idx, istioPlugin, err := findIstioCNIPlugin(plugins)
	if err != nil {
		return fmt.Errorf("%s: %w", cniConfigFilepath, err)
	}
	if idx == -1 {
		return fmt.Errorf("istio-cni plugin not found in %s", cniConfigFilepath)
	}
	if !pluginEqual(istioPlugin, desiredIstioPlugin) {
		return fmt.Errorf("istio-cni plugin contents differ in %s", cniConfigFilepath)
	}

	if !istioOwned {
		return nil
	}

	// When Istio owns the config, it must equal the primary CNI config
	// plus the istio-cni plugin (and the primary must not itself contain istio-cni).
	return validateIstioOwnedContents(cfg, cniConfigFilepath, cniConfigMap, desiredIstioBytes)
}

// validateIstioOwnedContents verifies the istio-owned config on disk equals the
// primary CNI config with the istio-cni plugin chained onto it - exactly what
// writeCNIConfig produces. The primary itself must not contain an istio-cni plugin
// (which would happen after a transition from non-istio-owned mode).
func validateIstioOwnedContents(cfg *config.InstallConfig, cniConfigFilepath string,
	ownedCNIConfigMap map[string]any, istioPluginBytes []byte,
) error {
	if len(cfg.CNIConfName) == 0 {
		return fmt.Errorf("no secondary CNI config name set to validate istio-owned config %s against", cniConfigFilepath)
	}
	primaryCNIConfigFilepath := filepath.Join(cfg.MountedCNINetDir, cfg.CNIConfName)
	primaryCNIConfig, err := util.ReadCNIConfigMap(primaryCNIConfigFilepath)
	if err != nil {
		return err
	}

	// The istio-cni plugin belongs only in the istio-owned config.
	if err := assertNoIstioCNIPlugin(primaryCNIConfig, primaryCNIConfigFilepath); err != nil {
		return err
	}

	// The istio-owned config must match what we would write from the current primary.
	expectedMap, err := chainedCNIConfigMap(cfg, istioPluginBytes, primaryCNIConfigFilepath, primaryCNIConfig)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(ownedCNIConfigMap, expectedMap) {
		return fmt.Errorf("istio owned cni plugin is not current")
	}

	return nil
}

// assertNoIstioCNIPlugin returns an error if the CNI config contains an istio-cni
// plugin, handling both a plugin list (.conflist) and a standalone plugin (.conf).
func assertNoIstioCNIPlugin(cniConfigMap map[string]any, cniConfigFilepath string) error {
	// A standalone .conf holds a single plugin directly, not a plugin list.
	if pluginType, ok := cniConfigMap["type"].(string); ok {
		if pluginType == "istio-cni" {
			return fmt.Errorf("primary CNI config %s contains an istio-cni plugin", cniConfigFilepath)
		}
		return nil
	}
	plugins, err := util.GetPlugins(cniConfigMap)
	if err != nil {
		return fmt.Errorf("%s: %w", cniConfigFilepath, err)
	}
	idx, _, err := findIstioCNIPlugin(plugins)
	if err != nil {
		return fmt.Errorf("%s: %w", cniConfigFilepath, err)
	}
	if idx != -1 {
		return fmt.Errorf("primary CNI config %s contains an istio-cni plugin", cniConfigFilepath)
	}
	return nil
}

func useIstioOwnedCNIConfig(cfg *config.InstallConfig) bool {
	return cfg.IstioOwnedCNIConfig && cfg.ChainedCNIPlugin && cfg.AmbientEnabled
}

// Sets isReady to true.
func setReady(isReady *atomic.Value) {
	installReady.Record(1)
	isReady.Store(true)
}

// Sets isReady to false.
func setNotReady(isReady *atomic.Value) {
	installReady.Record(0)
	isReady.Store(false)
}

// installationThrottle is a small wrapper around a rate limiter. It aims to avoid excessive writes to CNI configuration,
// and detect if there is a loop of requests, typically caused by another component constantly reverting our work.
// Where possible, the remediate steps are logged.
type installationThrottle struct {
	limiter *rate.Limiter
	hits    int
	in      *Installer
}

func newInstallationThrottle(in *Installer) *installationThrottle {
	return &installationThrottle{
		// Setup the limiter to once every 5s. We don't actually limit to only 1/5, this is just to use it to keep track
		// of whether we got a lot of requests
		limiter: rate.NewLimiter(rate.Limit(0.2), 1),
		hits:    0,
		in:      in,
	}
}

func (i *installationThrottle) Throttle(ctx context.Context) {
	res := i.limiter.Reserve()
	// Slightly weird usage of the limiter, as we are not strictly using it for limiting
	// First, we get a reservation. This will use up the limit for 5s
	if res.Delay() == 0 {
		// If its available, we haven't tried to install in over 5s, reset our hits and return
		i.hits = 0
		return
	}
	// Otherwise, wait. We only wait up to 1s.
	sleep.UntilContext(ctx, min(res.Delay(), time.Second))
	// Increment our hits. If we are spamming this loop, we will hit this many times as we continually are sending >1 RPS
	i.hits++
	// Log every 5 times to not spam too much (and not log on initial startup where some reconciling is expected
	if i.hits > 5 {
		detectedCNI := ""
		if strings.Contains(i.in.cniConfigFilepath, "cilium") {
			detectedCNI = "cilium"
		}
		hint := ""
		switch detectedCNI {
		case "cilium":
			hint = " Hint: Cilium CNI was detected; ensure 'cni.exclusive=false' in the Cilium configuration."
		}
		log.Warnf("Configuration has been reconciled multiple times in a short period of time. "+
			"This may be due to a conflicting component constantly reverting our work.%s", hint)
	}
}
