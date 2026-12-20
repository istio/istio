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

package validation

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	networking "istio.io/api/networking/v1alpha1"
	selector "istio.io/api/type/v1beta1"
	"istio.io/istio/pkg/config"
)

func TestValidateInboundTrafficPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, spec string
		valid      bool
	}{
		{"empty", `{}`, true},
		{"namespace selector", `{"selector":{}}`, true},
		{"selector", `{"selector":{"matchLabels":{"app":"reviews"}}}`, true},
		{"empty label key", `{"selector":{"matchLabels":{"":"reviews"}}}`, false},
		{"wildcard label key", `{"selector":{"matchLabels":{"app*":"reviews"}}}`, false},
		{"wildcard label value", `{"selector":{"matchLabels":{"app":"*"}}}`, false},
		{"service", `{"targetRefs":[{"kind":"Service","name":"reviews"}]}`, true},
		{"core service", `{"targetRefs":[{"group":"core","kind":"Service","name":"reviews"}]}`, true},
		{"gateway", `{"targetRefs":[{"group":"gateway.networking.k8s.io","kind":"Gateway","name":"ingress"}]}`, true},
		{"service entry", `{"targetRefs":[{"group":"networking.istio.io","kind":"ServiceEntry","name":"reviews"}]}`, false},
		{"gateway class", `{"targetRefs":[{"group":"gateway.networking.k8s.io","kind":"GatewayClass","name":"istio"}]}`, false},
		{"missing name", `{"targetRefs":[{"kind":"Service"}]}`, false},
		{"cross namespace", `{"targetRefs":[{"kind":"Service","name":"reviews","namespace":"other"}]}`, false},
		{"both attachments", `{"selector":{},"targetRefs":[{"kind":"Service","name":"reviews"}]}`, false},
		{"empty port override", `{"portLevelSettings":[{"port":{"number":8080}}]}`, true},
		{"missing port", `{"portLevelSettings":[{}]}`, false},
		{"duplicate ports", `{"portLevelSettings":[{"port":{"number":8080}},{"port":{"number":8080}}]}`, false},
		{"empty compression", `{"http":{"compression":{"response":{}}}}`, true},
		{"missing codec", `{"http":{"compression":{"response":{"compressors":[{}]}}}}`, false},
		{"all codecs", `{"http":{"compression":{"response":{"compressors":[{"zstd":{}},{"gzip":{}},{"brotli":{}}]}}}}`, true},
		{"zero threshold", `{"http":{"compression":{"response":{"compressors":[{"gzip":{},"minContentLength":0}]}}}}`, true},
		{"maximum threshold", `{"http":{"compression":{"response":{"compressors":[{"gzip":{},"minContentLength":4294967295}]}}}}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var policy networking.InboundTrafficPolicy
			if err := protojson.Unmarshal([]byte(tt.spec), &policy); err != nil {
				t.Fatal(err)
			}
			_, err := ValidateInboundTrafficPolicy(config.Config{Spec: &policy})
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, got %v", tt.valid, err)
			}
		})
	}
}

func TestInboundCompressionBounds(t *testing.T) {
	for _, bound := range []struct {
		codec, field string
		min, max     uint32
	}{
		{"gzip", "compressionLevel", 1, 9},
		{"gzip", "windowBits", 9, 15},
		{"gzip", "memoryLevel", 1, 9},
		{"gzip", "chunkSize", 4096, 65536},
		{"brotli", "quality", 0, 11},
		{"brotli", "windowBits", 10, 24},
		{"brotli", "inputBlockBits", 16, 24},
		{"brotli", "chunkSize", 4096, 65536},
		{"zstd", "compressionLevel", 1, 22},
		{"zstd", "chunkSize", 4096, 65536},
	} {
		values := []uint32{bound.min, bound.max, bound.max + 1}
		if bound.min > 0 {
			values = append(values, bound.min-1)
		}
		for _, value := range values {
			for _, portLevel := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/%d/port=%v", bound.codec, bound.field, value, portLevel), func(t *testing.T) {
					var http networking.HTTPSettings
					input := fmt.Sprintf(`{"compression":{"response":{"compressors":[{%q:{%q:%d}}]}}}`, bound.codec, bound.field, value)
					if err := protojson.Unmarshal([]byte(input), &http); err != nil {
						t.Fatal(err)
					}
					policy := &networking.InboundTrafficPolicy{Http: &http}
					if portLevel {
						policy.Http = nil
						policy.PortLevelSettings = []*networking.PortTrafficPolicy{{Port: &selector.PortSelector{Number: 8080}, Http: &http}}
					}
					_, err := ValidateInboundTrafficPolicy(config.Config{Spec: policy})
					valid := value >= bound.min && value <= bound.max
					if (err == nil) != valid {
						t.Fatalf("valid=%v, got %v", valid, err)
					}
				})
			}
		}
	}
}

func TestInboundTrafficPolicyLimits(t *testing.T) {
	for _, extra := range []int{0, 1} {
		for _, kind := range []string{"targets", "ports", "labels", "label value", "target name"} {
			t.Run(fmt.Sprintf("%s/extra=%d", kind, extra), func(t *testing.T) {
				policy := &networking.InboundTrafficPolicy{}
				switch kind {
				case "targets":
					for range 16 + extra {
						policy.TargetRefs = append(policy.TargetRefs, &selector.PolicyTargetReference{Kind: "Service", Name: "reviews"})
					}
				case "ports":
					for i := range 256 + extra {
						policy.PortLevelSettings = append(policy.PortLevelSettings, &networking.PortTrafficPolicy{Port: &selector.PortSelector{Number: uint32(i + 1)}})
					}
				case "labels":
					policy.Selector = &selector.WorkloadSelector{MatchLabels: map[string]string{}}
					for i := range 4096 + extra {
						policy.Selector.MatchLabels[fmt.Sprintf("key-%d", i)] = "value"
					}
				case "label value":
					policy.Selector = &selector.WorkloadSelector{MatchLabels: map[string]string{"app": strings.Repeat("a", 63+extra)}}
				case "target name":
					policy.TargetRefs = []*selector.PolicyTargetReference{{Kind: "Service", Name: strings.Repeat("a", 253+extra)}}
				}
				_, err := ValidateInboundTrafficPolicy(config.Config{Spec: policy})
				if (err == nil) != (extra == 0) {
					t.Fatalf("extra=%d, got %v", extra, err)
				}
			})
		}
	}
}

func TestInboundTrafficPolicyMalformedValues(t *testing.T) {
	for _, spec := range []config.Spec{
		(*networking.InboundTrafficPolicy)(nil),
		&networking.HTTPSettings{},
		&networking.InboundTrafficPolicy{TargetRefs: []*selector.PolicyTargetReference{nil}},
		&networking.InboundTrafficPolicy{PortLevelSettings: []*networking.PortTrafficPolicy{nil}},
		&networking.InboundTrafficPolicy{Http: &networking.HTTPSettings{Compression: &networking.CompressionSettings{
			Response: &networking.CompressionSettings_Response{Compressors: []*networking.Compressor{nil}},
		}}},
	} {
		if _, err := ValidateInboundTrafficPolicy(config.Config{Spec: spec}); err == nil {
			t.Errorf("expected rejection for %#v", spec)
		}
	}
}
