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

func TestDynamicModuleConfigEnvelope(t *testing.T) {
	pluginConfig, err := structpb.NewStruct(map[string]any{"nested": map[string]any{"enabled": true, "values": []any{"one", "two"}}})
	if err != nil {
		t.Fatal(err)
	}
	filterConfig, err := anypb.New(pluginConfig)
	if err != nil {
		t.Fatal(err)
	}
	original := &DynamicModuleConfigEnvelope{
		FilterConfig: filterConfig, PullPolicy: "Always", PullSecretRequired: true,
		PullSecret: []byte(`{"auths":{"registry":{"auth":"credentials"}}}`), ResourceVersion: "42",
	}
	encoded, err := original.ToAny()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalDynamicModuleConfigEnvelope(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded == nil {
		t.Fatal("missing envelope")
	}
	if !proto.Equal(decoded.FilterConfig, original.FilterConfig) {
		t.Fatalf("config changed: %v", decoded.FilterConfig)
	}
	assert.Equal(t, decoded.PullSecret, original.PullSecret)
	assert.Equal(t, decoded.ResourceVersion, original.ResourceVersion)
	assert.Equal(t, decoded.PullPolicy, original.PullPolicy)
	assert.Equal(t, decoded.PullSecretRequired, original.PullSecretRequired)
}

// An extension without plugin config must round-trip with no filter config, not an empty one.
func TestDynamicModuleConfigEnvelopeWithoutConfig(t *testing.T) {
	encoded, err := (&DynamicModuleConfigEnvelope{ResourceVersion: "42"}).ToAny()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalDynamicModuleConfigEnvelope(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded == nil || decoded.FilterConfig != nil || decoded.ResourceVersion != "42" {
		t.Fatalf("unexpected envelope: %+v", decoded)
	}
}

func TestDynamicModuleConfigEnvelopeInvalid(t *testing.T) {
	unrelated, err := anypb.New(wrapperspb.String("other extension"))
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range []*anypb.Any{nil, unrelated} {
		decoded, err := UnmarshalDynamicModuleConfigEnvelope(config)
		if err != nil || decoded != nil {
			t.Fatalf("unrelated config: %v, %v", decoded, err)
		}
	}
	if _, err := (*DynamicModuleConfigEnvelope)(nil).ToAny(); err == nil {
		t.Fatal("accepted missing envelope")
	}
	for _, data := range []string{`{"filterConfig":{"value":12}}`, `{"filterConfig":{},"pullSecret":"!"}`} {
		t.Run(data, func(t *testing.T) {
			value := &structpb.Struct{}
			if err := value.UnmarshalJSON([]byte(data)); err != nil {
				t.Fatal(err)
			}
			encoded, err := anypb.New(&udpa.TypedStruct{TypeUrl: DynamicModuleTransportType, Value: value})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := UnmarshalDynamicModuleConfigEnvelope(encoded); err == nil {
				t.Fatal("accepted malformed envelope")
			}
		})
	}
}

func TestRedactDynamicModuleConfigEnvelope(t *testing.T) {
	pluginConfig, err := anypb.New(wrapperspb.String("plugin config"))
	if err != nil {
		t.Fatal(err)
	}
	pullSecret := []byte(`{"auths":{"registry":{"auth":"credentials"}}}`)
	original := &DynamicModuleConfigEnvelope{
		FilterConfig: pluginConfig, PullPolicy: "Always", PullSecretRequired: true,
		PullSecret: pullSecret, ResourceVersion: "42",
	}
	encoded, err := original.ToAny()
	if err != nil {
		t.Fatal(err)
	}
	unchanged := proto.Clone(encoded)

	redacted, err := RedactDynamicModuleConfigEnvelope(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if redacted == nil {
		t.Fatal("pull secret was not redacted")
	}
	if !proto.Equal(encoded, unchanged) {
		t.Fatal("redaction modified its input")
	}
	// Compare the envelopes as transported, as the placeholder is not a valid encoding of a secret.
	want, got := &udpa.TypedStruct{}, &udpa.TypedStruct{}
	if err := encoded.UnmarshalTo(want); err != nil {
		t.Fatal(err)
	}
	if err := redacted.UnmarshalTo(got); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, got.Value.Fields["pullSecret"].GetStringValue(), "<Redacted>")
	// Only the pull secret may differ.
	want.Value.Fields["pullSecret"] = got.Value.Fields["pullSecret"]
	if !proto.Equal(got, want) {
		t.Fatalf("redaction changed other fields: %v", got)
	}

	withoutSecret, err := (&DynamicModuleConfigEnvelope{FilterConfig: pluginConfig, ResourceVersion: "42"}).ToAny()
	if err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]*anypb.Any{"missing": nil, "other type": pluginConfig, "no pull secret": withoutSecret} {
		t.Run(name, func(t *testing.T) {
			redacted, err := RedactDynamicModuleConfigEnvelope(config)
			if err != nil || redacted != nil {
				t.Fatalf("unexpected redaction: %v, %v", redacted, err)
			}
		})
	}
}
