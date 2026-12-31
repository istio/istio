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

package model

import (
	"testing"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"istio.io/istio/pkg/test/util/assert"
)

func dynamicModuleEnvelopeWithSecret(t *testing.T) *DynamicModuleConfigEnvelope {
	t.Helper()
	pluginConfig, err := structpb.NewStruct(map[string]any{"nested": map[string]any{"enabled": true, "values": []any{"one", "two"}}})
	assert.NoError(t, err)
	filterConfig, err := anypb.New(pluginConfig)
	assert.NoError(t, err)
	return &DynamicModuleConfigEnvelope{
		FilterConfig: filterConfig, PullPolicy: "Always", PullSecretRequired: true,
		PullSecret: []byte(`{"auths":{"registry":{"auth":"credentials"}}}`), ResourceVersion: "42",
	}
}

func TestDynamicModuleConfigEnvelope(t *testing.T) {
	for name, want := range map[string]*DynamicModuleConfigEnvelope{
		"all fields":            dynamicModuleEnvelopeWithSecret(t),
		"without plugin config": {ResourceVersion: "42"},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := want.ToAny()
			assert.NoError(t, err)
			got, err := UnmarshalDynamicModuleConfigEnvelope(encoded)
			assert.NoError(t, err)
			assert.Equal(t, got, want)
		})
	}
}

func TestDynamicModuleConfigEnvelopeUnrelated(t *testing.T) {
	unrelated, err := anypb.New(wrapperspb.String("other extension"))
	assert.NoError(t, err)
	for name, config := range map[string]*anypb.Any{"missing": nil, "other type": unrelated} {
		t.Run(name, func(t *testing.T) {
			decoded, err := UnmarshalDynamicModuleConfigEnvelope(config)
			assert.NoError(t, err)
			assert.Equal(t, decoded, nil)
			redacted, err := RedactDynamicModuleConfigEnvelope(config)
			assert.NoError(t, err)
			assert.Equal(t, redacted, nil)
		})
	}
}

func TestDynamicModuleConfigEnvelopeInvalid(t *testing.T) {
	_, err := (*DynamicModuleConfigEnvelope)(nil).ToAny()
	assert.Error(t, err)
	for name, data := range map[string]string{
		"invalid filter config":   `{"filterConfig":{"value":12}}`,
		"invalid secret encoding": `{"filterConfig":{},"pullSecret":"!"}`,
	} {
		t.Run(name, func(t *testing.T) {
			value := &structpb.Struct{}
			assert.NoError(t, value.UnmarshalJSON([]byte(data)))
			encoded, err := anypb.New(&udpa.TypedStruct{TypeUrl: DynamicModuleTransportType, Value: value})
			assert.NoError(t, err)
			_, err = UnmarshalDynamicModuleConfigEnvelope(encoded)
			assert.Error(t, err)
		})
	}
}

func TestRedactDynamicModuleConfigEnvelope(t *testing.T) {
	original := dynamicModuleEnvelopeWithSecret(t)
	encoded, err := original.ToAny()
	assert.NoError(t, err)
	unchanged := proto.Clone(encoded)
	redacted, err := RedactDynamicModuleConfigEnvelope(encoded)
	assert.NoError(t, err)
	if !proto.Equal(encoded, unchanged) {
		t.Fatal("redaction modified its input")
	}

	// Compare the envelopes as transported, as the placeholder is not a valid encoding of a secret.
	want, got := &udpa.TypedStruct{}, &udpa.TypedStruct{}
	assert.NoError(t, encoded.UnmarshalTo(want))
	assert.NoError(t, redacted.UnmarshalTo(got))
	want.Value.Fields["pullSecret"] = structpb.NewStringValue("<Redacted>")
	assert.Equal(t, got, want)

	withoutSecret, err := (&DynamicModuleConfigEnvelope{FilterConfig: original.FilterConfig, ResourceVersion: original.ResourceVersion}).ToAny()
	assert.NoError(t, err)
	redacted, err = RedactDynamicModuleConfigEnvelope(withoutSecret)
	assert.NoError(t, err)
	assert.Equal(t, redacted, nil)
}
