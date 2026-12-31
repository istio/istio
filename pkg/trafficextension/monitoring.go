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

package trafficextension

import (
	"strconv"

	"istio.io/istio/pkg/monitoring"
)

// Const strings for label value.
const (
	// Extension type label values.
	wasmExtensionType          = "wasm"
	dynamicModuleExtensionType = "dynamic_module"

	// For remote fetch metric.
	fetchSuccess     = "success"
	downloadFailure  = "download_failure"
	manifestFailure  = "manifest_failure"
	checksumMismatch = "checksum_mismatched"

	// For config conversion metric.
	conversionSuccess   = "success"
	noRemoteLoad        = "no_remote_load"
	marshalFailure      = "marshal_failure"
	unmarshalFailure    = "unmarshal_failure"
	fetchFailure        = "fetch_failure"
	missRemoteFetchHint = "miss_remote_fetch_hint"
	// The proxy has not opted in to DynamicModules with ISTIO_META_ENABLE_DYNAMIC_MODULES.
	dynamicModulesDisabled = "dynamic_modules_disabled"
)

var (
	extensionTypeTag = monitoring.CreateLabel("extension_type")
	hitTag           = monitoring.CreateLabel("hit")
	resultTag        = monitoring.CreateLabel("result")

	trafficExtensionCacheEntries = monitoring.NewGauge(
		"traffic_extension_cache_entries",
		"number of traffic extension remote fetch cache entries.",
	)

	trafficExtensionCacheLookupCount = monitoring.NewSum(
		"traffic_extension_cache_lookup_count",
		"number of traffic extension remote fetch cache lookups.",
	)

	trafficExtensionRemoteFetchCount = monitoring.NewSum(
		"traffic_extension_remote_fetch_count",
		"number of traffic extension remote fetches and results, including success, download failure, and checksum mismatch.",
	)

	trafficExtensionConfigConversionCount = monitoring.NewSum(
		"traffic_extension_config_conversion_count",
		"number of traffic extension config conversions and results, including success, no remote load, "+
			"marshal failure, remote fetch failure, miss remote fetch hint.",
	)

	trafficExtensionConfigConversionDuration = monitoring.NewDistribution(
		"traffic_extension_config_conversion_duration",
		"Total time in milliseconds istio-agent spends on converting remote load in traffic extension config.",
		[]float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384},
	)

	// Deprecated: the Wasm metrics below were renamed to the traffic_extension_ metrics above. They are still
	// published, with their original names and labels, for Wasm extensions so existing dashboards and alerts keep
	// working. They will be removed in the release after the rename.
	wasmCacheEntries = monitoring.NewGauge(
		"wasm_cache_entries",
		"Deprecated: use traffic_extension_cache_entries. number of Wasm remote fetch cache entries.",
	)

	wasmCacheLookupCount = monitoring.NewSum(
		"wasm_cache_lookup_count",
		"Deprecated: use traffic_extension_cache_lookup_count. number of Wasm remote fetch cache lookups.",
	)

	wasmRemoteFetchCount = monitoring.NewSum(
		"wasm_remote_fetch_count",
		"Deprecated: use traffic_extension_remote_fetch_count. number of Wasm remote fetches and results, "+
			"including success, download failure, and checksum mismatch.",
	)

	wasmConfigConversionCount = monitoring.NewSum(
		"wasm_config_conversion_count",
		"Deprecated: use traffic_extension_config_conversion_count. number of Wasm config conversions and results, "+
			"including success, no remote load, marshal failure, remote fetch failure, miss remote fetch hint.",
	)

	wasmConfigConversionDuration = monitoring.NewDistribution(
		"wasm_config_conversion_duration",
		"Deprecated: use traffic_extension_config_conversion_duration. Total time in milliseconds istio-agent spends "+
			"on converting remote load in Wasm config.",
		[]float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384},
	)
)

func extensionTypeForModule(dynamicModule bool) string {
	if dynamicModule {
		return dynamicModuleExtensionType
	}
	return wasmExtensionType
}

// recordCacheEntries records the cache size. The deprecated wasm_ metric is only recorded for Wasm extensions.
func recordCacheEntries(extensionType string, entries float64) {
	trafficExtensionCacheEntries.With(extensionTypeTag.Value(extensionType)).Record(entries)
	if extensionType == wasmExtensionType {
		wasmCacheEntries.Record(entries)
	}
}

// incCacheLookup counts a cache lookup. The deprecated wasm_ metric is only recorded for Wasm extensions.
func incCacheLookup(extensionType string, hit bool) {
	trafficExtensionCacheLookupCount.With(extensionTypeTag.Value(extensionType), hitTag.Value(strconv.FormatBool(hit))).Increment()
	if extensionType == wasmExtensionType {
		wasmCacheLookupCount.With(hitTag.Value(strconv.FormatBool(hit))).Increment()
	}
}

// incRemoteFetch counts a remote fetch with its result. The deprecated wasm_ metric is only recorded for Wasm extensions.
func incRemoteFetch(extensionType, result string) {
	trafficExtensionRemoteFetchCount.With(extensionTypeTag.Value(extensionType), resultTag.Value(result)).Increment()
	if extensionType == wasmExtensionType {
		wasmRemoteFetchCount.With(resultTag.Value(result)).Increment()
	}
}

// incConfigConversion counts a config conversion with its result. The deprecated wasm_ metric is only recorded for Wasm extensions.
func incConfigConversion(extensionType, result string) {
	trafficExtensionConfigConversionCount.With(extensionTypeTag.Value(extensionType), resultTag.Value(result)).Increment()
	if extensionType == wasmExtensionType {
		wasmConfigConversionCount.With(resultTag.Value(result)).Increment()
	}
}

// recordConfigConversionDuration records the time in milliseconds spent converting one ECDS response. A response
// can mix extension types, so the metric has no extension_type label, and the deprecated wasm_ metric is recorded
// for every response, as it was before the rename.
func recordConfigConversionDuration(millis float64) {
	trafficExtensionConfigConversionDuration.Record(millis)
	wasmConfigConversionDuration.Record(millis)
}
