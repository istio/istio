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
	"testing"

	"istio.io/istio/pkg/monitoring/monitortest"
)

func TestIncRemoteFetchEmitsDeprecatedWasmMetric(t *testing.T) {
	t.Run("wasm emits new and deprecated metrics", func(t *testing.T) {
		mt := monitortest.New(t)
		incRemoteFetch(wasmExtensionType, downloadFailure)
		mt.Assert("traffic_extension_remote_fetch_count",
			map[string]string{"result": downloadFailure, "extension_type": wasmExtensionType}, monitortest.Exactly(1))
		mt.Assert("wasm_remote_fetch_count", map[string]string{"result": downloadFailure}, monitortest.Exactly(1))
	})
	t.Run("other extension types only emit the new metric", func(t *testing.T) {
		mt := monitortest.New(t)
		incRemoteFetch("other", downloadFailure)
		mt.Assert("traffic_extension_remote_fetch_count",
			map[string]string{"result": downloadFailure, "extension_type": "other"}, monitortest.Exactly(1))
		mt.Assert("wasm_remote_fetch_count", map[string]string{"result": downloadFailure}, monitortest.Exactly(0))
	})
}

func TestIncConfigConversionEmitsDeprecatedWasmMetric(t *testing.T) {
	t.Run("wasm emits new and deprecated metrics", func(t *testing.T) {
		mt := monitortest.New(t)
		incConfigConversion(wasmExtensionType, unmarshalFailure)
		mt.Assert("traffic_extension_config_conversion_count",
			map[string]string{"result": unmarshalFailure, "extension_type": wasmExtensionType}, monitortest.Exactly(1))
		mt.Assert("wasm_config_conversion_count", map[string]string{"result": unmarshalFailure}, monitortest.Exactly(1))
	})
	t.Run("other extension types only emit the new metric", func(t *testing.T) {
		mt := monitortest.New(t)
		incConfigConversion("other", unmarshalFailure)
		mt.Assert("traffic_extension_config_conversion_count",
			map[string]string{"result": unmarshalFailure, "extension_type": "other"}, monitortest.Exactly(1))
		mt.Assert("wasm_config_conversion_count", map[string]string{"result": unmarshalFailure}, monitortest.Exactly(0))
	})
}
