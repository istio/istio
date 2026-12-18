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

import "istio.io/istio/pkg/log"

// dualScope writes every message to each of its scopes.
type dualScope []*log.Scope

func (d dualScope) Debugf(format string, args ...any) {
	for _, s := range d {
		s.Debugf(format, args...)
	}
}

func (d dualScope) Infof(format string, args ...any) {
	for _, s := range d {
		s.Infof(format, args...)
	}
}

func (d dualScope) Warnf(format string, args ...any) {
	for _, s := range d {
		s.Warnf(format, args...)
	}
}

func (d dualScope) Errorf(format string, args ...any) {
	for _, s := range d {
		s.Errorf(format, args...)
	}
}

// trafficextensionLog logs to the trafficextension scope and to the deprecated wasm scope, so that existing
// logging configuration such as --log_output_level=wasm:debug keeps working. The wasm scope will be removed in
// the release after the rename.
var trafficextensionLog = dualScope{
	log.RegisterScope("trafficextension", "Traffic extension module fetching, caching and config conversion"),
	log.RegisterScope("wasm", "Deprecated: use the trafficextension scope"),
}
