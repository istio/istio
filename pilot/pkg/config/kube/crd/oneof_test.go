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

package crd

import (
	"testing"

	"istio.io/istio/pkg/config/schema/collections"
	"istio.io/istio/pkg/config/schema/resource"
)

func TestCheckSpecOneofs(t *testing.T) {
	cases := []struct {
		name    string
		schema  resource.Schema
		spec    map[string]any
		wantErr bool
	}{
		{
			name:   "single member",
			schema: collections.TrafficExtension,
			spec:   map[string]any{"wasm": map[string]any{}},
		},
		{
			name:   "no members",
			schema: collections.TrafficExtension,
			spec:   map[string]any{"targetRefs": []any{}},
		},
		{
			name:    "wasm and lua",
			schema:  collections.TrafficExtension,
			spec:    map[string]any{"wasm": map[string]any{}, "lua": map[string]any{}},
			wantErr: true,
		},
		{
			name:    "wasm and dynamicModule",
			schema:  collections.TrafficExtension,
			spec:    map[string]any{"wasm": map[string]any{}, "dynamicModule": map[string]any{}},
			wantErr: true,
		},
		{
			name:    "all three members",
			schema:  collections.TrafficExtension,
			spec:    map[string]any{"wasm": map[string]any{}, "lua": map[string]any{}, "dynamicModule": map[string]any{}},
			wantErr: true,
		},
		{
			name:    "snake_case spelling counts",
			schema:  collections.TrafficExtension,
			spec:    map[string]any{"wasm": map[string]any{}, "dynamic_module": map[string]any{}},
			wantErr: true,
		},
		{
			name:    "both spellings of one field",
			schema:  collections.TrafficExtension,
			spec:    map[string]any{"dynamicModule": map[string]any{}, "dynamic_module": map[string]any{}},
			wantErr: true,
		},
		{
			name:   "null proto spelling next to set JSON spelling",
			schema: collections.TrafficExtension,
			spec:   map[string]any{"dynamicModule": map[string]any{}, "dynamic_module": nil},
		},
		{
			name:   "null member does not count",
			schema: collections.TrafficExtension,
			spec:   map[string]any{"wasm": nil, "lua": map[string]any{}},
		},
		{
			name:   "nil spec",
			schema: collections.TrafficExtension,
			spec:   nil,
		},
		{
			name:   "schema without oneofs",
			schema: collections.VirtualService,
			spec:   map[string]any{"hosts": []any{"a"}, "http": []any{}},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckSpecOneofs(tt.schema, tt.spec)
			if tt.wantErr != (err != nil) {
				t.Fatalf("CheckSpecOneofs() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
