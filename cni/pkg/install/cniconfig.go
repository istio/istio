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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/containernetworking/cni/libcni"
	"sigs.k8s.io/yaml"

	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/cni/pkg/plugin"
	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/file"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/util/sets"
)

// buildIstioCNIPlugin returns the marshaled istio-cni plugin JSON for the current config.
func buildIstioCNIPlugin(cfg *config.InstallConfig) ([]byte, error) {
	selectors := []util.EnablementSelector{}
	if err := yaml.Unmarshal([]byte(cfg.AmbientEnablementSelector), &selectors); err != nil {
		return nil, fmt.Errorf("failed to parse ambient enablement selector: %v", err)
	}
	pluginConfig := plugin.Config{
		PluginLogLevel:              cfg.PluginLogLevel,
		CNIAgentRunDir:              cfg.CNIAgentRunDir,
		AmbientEnabled:              cfg.AmbientEnabled,
		EnablementSelectors:         selectors,
		ExcludeNamespaces:           util.SplitExcludeNamespaces(cfg.ExcludeNamespaces),
		PodNamespace:                cfg.PodNamespace,
		NativeNftables:              cfg.NativeNftables,
		EnableAmbientDetectionRetry: cfg.EnableAmbientDetectionRetry,
	}
	pluginConfig.Name = "istio-cni"
	pluginConfig.Type = "istio-cni"
	pluginConfig.CNIVersion = "0.3.1"

	marshalledJSON, err := json.MarshalIndent(pluginConfig, "", "  ")
	if err != nil {
		return nil, err
	}

	return append(marshalledJSON, "\n"...), nil
}

func createCNIConfigFile(ctx context.Context, cfg *config.InstallConfig) (string, error) {
	istioPlugin, err := buildIstioCNIPlugin(cfg)
	if err != nil {
		return "", err
	}
	return writeCNIConfig(ctx, istioPlugin, cfg)
}

// writeCNIConfig will
// 1. read in the existing CNI config file from the primary config
// 2. append the `istio`-specific entry
// 3. write the combined result back out to the same path (or
// to the istio owned CNI config path if enabled), overwriting the original
func writeCNIConfig(ctx context.Context, istioPlugin []byte, cfg *config.InstallConfig) (string, error) {
	// if useIstioOwnedCNIConfig is true, cfg.CNIConfigName should not be empty
	if len(cfg.CNIConfName) == 0 && useIstioOwnedCNIConfig(cfg) {
		// primary CNI config name is not specified, undefined behavior
		return "", fmt.Errorf("primary CNI config name is not specified, cannot write CNI config")
	}
	// stale istio-owned configs are removed after this write, so they must not be picked as the primary
	stale, _ := staleIstioOwnedNames(cfg)
	// get the CNI config file path for the primary CNI config
	cniConfigFilepath, err := getCNIConfigFilepath(ctx, cfg.CNIConfName, cfg.MountedCNINetDir, cfg.ChainedCNIPlugin, stale)
	if err != nil {
		return "", err
	}
	if useIstioOwnedCNIConfig(cfg) && isMultusWrapperConfig(cniConfigFilepath) {
		return "", fmt.Errorf("Multus wrapper %s cannot be the primary CNI config", cniConfigFilepath)
	}

	var cleanup func() error

	if cfg.ChainedCNIPlugin {
		// If useIstioOwnedCNIConfig is true then we are copying the configuration from the primary CNI config file
		// otherwise, we are overwriting the existing primary cni config
		if !file.Exists(cniConfigFilepath) {
			return "", fmt.Errorf("CNI config file %s removed during configuration", cniConfigFilepath)
		}
		// This section overwrites an existing plugins list entry for istio-cni
		existingMap, err := util.ReadCNIConfigMap(cniConfigFilepath)
		if err != nil {
			return "", err
		}

		if useIstioOwnedCNIConfig(cfg) {
			// getCNIConfigFilepath may resolve a .conf/.conflist fallback whose name
			// differs from the configured one; record the actual primary config name so
			// later reconciliation and validation read the correct file.
			cfg.CNIConfName = filepath.Base(cniConfigFilepath)

			// The istio-cni plugin belongs only in the istio-owned CNI config.
			// Remove the istio-cni plugin from the primary after we have written the new
			// istio-cni config.
			primaryCNIConfig := cniConfigFilepath
			cleanup = func() error {
				if err := removeIstioCNIFromPrimary(primaryCNIConfig, cfg.CNIConfFileMode()); err != nil {
					installLog.Errorf("Failed to remove the istio-cni plugin from the primary CNI config file %v: %v", primaryCNIConfig, err)
					return err
				}
				return nil
			}
		}

		mergedMap, err := chainedCNIConfigMap(cfg, istioPlugin, cniConfigFilepath, existingMap)
		if err != nil {
			return "", err
		}
		if istioPlugin, err = util.MarshalCNIConfig(mergedMap); err != nil {
			return "", err
		}
	}

	if useIstioOwnedCNIConfig(cfg) {
		// If useIstioOwnedCNIConfig is true, write to the istio owned CNI config path
		cniConfigFilepath = filepath.Join(cfg.MountedCNINetDir, cfg.IstioOwnedCNIConfigFilename)
	}

	// Determine the file mode: when modifying the primary CNI config (chained, non-istio-owned),
	// preserve the existing file's permissions. Otherwise, use the configured mode.
	fileMode := cfg.CNIConfFileMode()
	if cfg.ChainedCNIPlugin && !useIstioOwnedCNIConfig(cfg) {
		if info, statErr := os.Stat(cniConfigFilepath); statErr == nil {
			fileMode = info.Mode()
		}
	}

	// Other CNIs watch this dir and may copy our config on every write (e.g. Antrea chaining
	// on the istio-owned config), so an unchanged config must not be rewritten.
	changed := true
	if existing, readErr := os.ReadFile(cniConfigFilepath); readErr == nil && bytes.Equal(existing, istioPlugin) &&
		!strings.HasSuffix(cniConfigFilepath, ".conf") {
		changed = false
		installLog.Debugf("CNI config %s is unchanged, not rewriting", cniConfigFilepath)
		// chmod raises no close_write, so fixing the mode does not trigger a copy
		if info, statErr := os.Stat(cniConfigFilepath); statErr == nil && info.Mode().Perm() != fileMode.Perm() {
			if err = os.Chmod(cniConfigFilepath, fileMode.Perm()); err != nil {
				installLog.Errorf("Failed to set mode on CNI config file %v: %v", cniConfigFilepath, err)
				return cniConfigFilepath, err
			}
		}
	} else if err = file.AtomicWrite(cniConfigFilepath, istioPlugin, fileMode); err != nil {
		installLog.Errorf("Failed to write CNI config file %v: %v", cniConfigFilepath, err)
		return cniConfigFilepath, err
	}

	if cfg.ChainedCNIPlugin && strings.HasSuffix(cniConfigFilepath, ".conf") {
		// If the old CNI config filename ends with .conf, rename it to .conflist, because it has to be changed to a list
		installLog.Infof("Renaming %s extension to .conflist", cniConfigFilepath)
		err = os.Rename(cniConfigFilepath, cniConfigFilepath+"list")
		if err != nil {
			installLog.Errorf("Failed to rename CNI config file %v: %v", cniConfigFilepath, err)
			return cniConfigFilepath, err
		}
		cniConfigFilepath += "list"
	}

	if changed {
		notifyCloseWrite(cniConfigFilepath)
		installLog.Infof("Wrote CNI config to %s", cniConfigFilepath)
	}

	if cleanup != nil {
		if err := cleanup(); err != nil {
			return "", err
		}
	}

	return cniConfigFilepath, nil
}

// notifyCloseWrite opens and closes the file without writing so watchers that only
// listen for close_write on the final name (e.g. Antrea's chaining installer) see the
// update. AtomicWrite replaces the file with a rename, which only raises moved_to.
func notifyCloseWrite(path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		installLog.Debugf("failed to open %s to notify watchers: %v", path, err)
		return
	}
	_ = f.Close()
}

// If configured as chained CNI plugin, waits indefinitely for a main CNI config file to exist before returning
// Or until cancelled by parent context
func getCNIConfigFilepath(ctx context.Context, cniConfName, mountedCNINetDir string, chained bool, exclude sets.String) (string, error) {
	if !chained {
		if len(cniConfName) == 0 {
			cniConfName = "YYY-istio-cni.conf"
		}
		return filepath.Join(mountedCNINetDir, cniConfName), nil
	}

	watcher, err := util.CreateFileWatcher(mountedCNINetDir)
	if err != nil {
		return "", err
	}
	defer watcher.Close()

	for len(cniConfName) == 0 {
		cniConfNames, err := getConfigFilenames(mountedCNINetDir, exclude)
		if err == nil || len(cniConfNames) > 0 {
			cniConfName = cniConfNames[0]
			break
		}
		installLog.Warnf("Istio CNI is configured as chained plugin, but cannot find existing CNI network config: %v", err)
		installLog.Infof("Waiting for CNI network config file to be written in %v...", mountedCNINetDir)
		if err := watcher.Wait(ctx); err != nil {
			return "", err
		}
	}

	cniConfigFilepath := filepath.Join(mountedCNINetDir, cniConfName)

	for !file.Exists(cniConfigFilepath) {
		if strings.HasSuffix(cniConfigFilepath, ".conf") && file.Exists(cniConfigFilepath+"list") {
			installLog.Infof("%s doesn't exist, but %[1]slist does; Using it as the CNI config file instead.", cniConfigFilepath)
			cniConfigFilepath += "list"
		} else if strings.HasSuffix(cniConfigFilepath, ".conflist") && file.Exists(cniConfigFilepath[:len(cniConfigFilepath)-4]) {
			installLog.Infof("%s doesn't exist, but %s does; Using it as the CNI config file instead.", cniConfigFilepath, cniConfigFilepath[:len(cniConfigFilepath)-4])
			cniConfigFilepath = cniConfigFilepath[:len(cniConfigFilepath)-4]
		} else {
			installLog.Infof("CNI config file %s does not exist. Waiting for file to be written...", cniConfigFilepath)
			if err := watcher.Wait(ctx); err != nil {
				return "", err
			}
		}
	}

	installLog.Debugf("CNI config file %s exists, proceeding", cniConfigFilepath)

	return cniConfigFilepath, err
}

// Follows similar semantics as kubelet
// Will return all CNI config filenames in the given directory with .conf or .conflist extensions,
// skipping excluded filenames
// https://github.com/kubernetes/kubernetes/blob/954996e231074dc7429f7be1256a579bedd8344c/pkg/kubelet/dockershim/network/cni/cni.go#L144-L184
func getConfigFilenames(confDir string, exclude sets.String) ([]string, error) {
	files, err := libcni.ConfFiles(confDir, []string{".conf", ".conflist"})
	switch {
	case err != nil:
		return nil, err
	case len(files) == 0:
		return nil, fmt.Errorf("no networks found in %s", confDir)
	}

	sort.Strings(files)

	var validFiles []string
	for _, confFile := range files {
		if exclude.Contains(filepath.Base(confFile)) {
			continue
		}
		var confList *libcni.NetworkConfigList
		if strings.HasSuffix(confFile, ".conflist") {
			confList, err = libcni.ConfListFromFile(confFile)
			if err != nil {
				installLog.Warnf("Error loading CNI config list file %s: %v", confFile, err)
				continue
			}
		} else {
			//nolint:staticcheck
			conf, err := libcni.ConfFromFile(confFile)
			if err != nil {
				installLog.Warnf("Error loading CNI config file %s: %v", confFile, err)
				continue
			}
			// Ensure the config has a "type" so we know what plugin to run.
			// Also catches the case where somebody put a conflist into a conf file.
			if conf.Network.Type == "" {
				installLog.Warnf("Error loading CNI config file %s: no 'type'; perhaps this is a .conflist?", confFile)
				continue
			}

			//nolint:staticcheck
			confList, err = libcni.ConfListFromConf(conf)
			if err != nil {
				installLog.Warnf("Error converting CNI config file %s to list: %v", confFile, err)
				continue
			}
		}
		if len(confList.Plugins) == 0 {
			installLog.Warnf("CNI config list %s has no networks, skipping", confList.Name)
			continue
		}
		validFiles = append(validFiles, filepath.Base(confFile))
	}

	if len(validFiles) == 0 {
		return nil, fmt.Errorf("no valid networks found in %s", confDir)
	}

	return validFiles, nil
}

// findIstioCNIPlugin returns the index and decoded contents of the istio-cni
// plugin within a CNI plugin list, or (-1, nil, nil) when the list contains no
// istio-cni plugin. It returns an error if any plugin in the list is malformed.
func findIstioCNIPlugin(plugins []any) (int, map[string]any, error) {
	for i, rawPlugin := range plugins {
		plugin, err := util.GetPlugin(rawPlugin)
		if err != nil {
			return -1, nil, err
		}
		if plugin["type"] == "istio-cni" {
			return i, plugin, nil
		}
	}
	return -1, nil, nil
}

// removeIstioCNIFromPrimary rewrites the primary CNI config at cniConfigFilepath to
// drop any istio-cni plugin from its plugin list.
func removeIstioCNIFromPrimary(cniConfigFilepath string, fileMode os.FileMode) error {
	primaryCfg, err := util.ReadCNIConfigMap(cniConfigFilepath)
	if err != nil {
		return err
	}
	plugins, err := util.GetPlugins(primaryCfg)
	if err != nil {
		// A standalone .conf primary has no plugin list and cannot chain istio-cni.
		return nil
	}

	idx, _, err := findIstioCNIPlugin(plugins)
	if err != nil {
		return fmt.Errorf("primary CNI plugin: %v", err)
	}
	if idx == -1 {
		return nil
	}

	primaryCfg["plugins"] = append(plugins[:idx], plugins[idx+1:]...)
	updatedConfig, err := util.MarshalCNIConfig(primaryCfg)
	if err != nil {
		return err
	}

	// Preserve the existing file permissions when rewriting the primary CNI config.
	if info, statErr := os.Stat(cniConfigFilepath); statErr == nil {
		fileMode = info.Mode()
	}
	if err := file.AtomicWrite(cniConfigFilepath, updatedConfig, fileMode); err != nil {
		return err
	}
	notifyCloseWrite(cniConfigFilepath)
	installLog.Infof("removed istio-cni plugin from primary CNI config %s", cniConfigFilepath)
	return nil
}

// chainedCNIConfigMap returns the config istio-cni writes for the primary config at
// primaryPath. Both writing and validation use it so they agree on the network name.
func chainedCNIConfigMap(cfg *config.InstallConfig, istioPlugin []byte, primaryPath string, primary map[string]any) (map[string]any, error) {
	merged, err := insertCNIConfigMap(istioPlugin, primary)
	if err != nil {
		return nil, err
	}
	primaryType, ok := primary["type"]
	if !ok {
		return merged, nil
	}
	// Keep the name we wrote before (k8s-pod-network on older releases), since
	// host-local stores leases per network name. Check both the in-place and
	// istio-owned outputs so switching between modes doesn't rename it either.
	for _, p := range previousChainedConfigPaths(cfg, primaryPath) {
		if name := previousChainedNetworkName(p, primaryType); name != "" {
			merged["name"] = name
			break
		}
	}
	return merged, nil
}

// previousChainedConfigPaths lists the files istio-cni may have written for the primary
// config at primaryPath, starting with the one for the current mode.
func previousChainedConfigPaths(cfg *config.InstallConfig, primaryPath string) []string {
	inPlace := primaryPath + "list"
	stale, current := staleIstioOwnedNames(cfg)
	var owned []string
	if current != "" {
		owned = append(owned, filepath.Join(cfg.MountedCNINetDir, current))
	}
	for _, name := range sets.SortedList(stale) {
		owned = append(owned, filepath.Join(cfg.MountedCNINetDir, name))
	}
	if useIstioOwnedCNIConfig(cfg) {
		return append(owned, inPlace)
	}
	return append([]string{inPlace}, owned...)
}

// previousChainedNetworkName returns the name of the plugin list at path if it chains
// istio-cni onto a plugin of primaryType, or "" otherwise.
func previousChainedNetworkName(path string, primaryType any) string {
	previous, err := util.ReadCNIConfigMap(path)
	if err != nil {
		return ""
	}
	name, ok := previous["name"].(string)
	if !ok || name == "" {
		return ""
	}
	plugins, err := util.GetPlugins(previous)
	if err != nil {
		return ""
	}
	if idx, _, err := findIstioCNIPlugin(plugins); err != nil || idx == -1 {
		return ""
	}
	first, err := util.GetPlugin(plugins[0])
	if err != nil || first["type"] != primaryType {
		return ""
	}
	return name
}

// insertCNIConfigMap chains the istio-cni plugin (istioMap) onto the existing CNI
// config (existingMap), returning the combined config map. A standalone .conf is
// wrapped into a plugin list; any pre-existing istio-cni plugin in a list is replaced.
// Both istioMap and existingMap are mutated.
func insertCNIConfigMap(istioPlugin []byte, existingMap map[string]any) (map[string]any, error) {
	var istioMap map[string]any
	err := json.Unmarshal(istioPlugin, &istioMap)
	if err != nil {
		return nil, fmt.Errorf("error loading Istio CNI config (JSON error): %v", err)
	}

	delete(istioMap, "cniVersion")

	if _, ok := existingMap["type"]; ok {
		existingMap = maps.Clone(existingMap)
		// Assume it is a regular network conf file
		delete(existingMap, "cniVersion")

		plugins := make([]any, 2)
		plugins[0] = existingMap
		plugins[1] = istioMap

		networkName, ok := existingMap["name"].(string)
		if !ok || networkName == "" {
			networkName = "k8s-pod-network"
		}

		return map[string]any{
			"name":       networkName,
			"cniVersion": "0.3.1",
			"plugins":    plugins,
		}, nil
	}

	// Assume it is a network list file
	plugins, err := util.GetPlugins(existingMap)
	if err != nil {
		return nil, fmt.Errorf("existing CNI config: %v", err)
	}

	idx, _, err := findIstioCNIPlugin(plugins)
	if err != nil {
		return nil, fmt.Errorf("existing CNI plugin: %v", err)
	}
	if idx != -1 {
		plugins = append(plugins[:idx], plugins[idx+1:]...)
	}

	cniConfig := maps.Clone(existingMap)
	cniConfig["plugins"] = append(plugins, istioMap)
	return cniConfig, nil
}
