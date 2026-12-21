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
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/wrapperspb"

	networking "istio.io/api/networking/v1alpha1"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/validation/agent"
	"istio.io/istio/pkg/util/sets"
)

// ValidateInboundTrafficPolicy checks the attachment, port overrides, and compressor settings.
var ValidateInboundTrafficPolicy = RegisterValidateFunc("ValidateInboundTrafficPolicy",
	func(cfg config.Config) (Warning, error) {
		spec, ok := cfg.Spec.(*networking.InboundTrafficPolicy)
		if !ok || spec == nil {
			return nil, fmt.Errorf("cannot cast to InboundTrafficPolicy")
		}
		v := validateWorkloadSelector(spec.Selector)
		if spec.Selector != nil && len(spec.TargetRefs) > 0 {
			v = appendErrorf(v, "only one of targetRefs or selector can be set")
		}
		if len(spec.GetSelector().GetMatchLabels()) > 4096 {
			v = appendErrorf(v, "selector.matchLabels must contain at most 4096 entries")
		}
		for _, value := range spec.GetSelector().GetMatchLabels() {
			if utf8.RuneCountInString(value) > 63 {
				v = appendErrorf(v, "selector label values must contain at most 63 characters")
			}
		}
		if len(spec.TargetRefs) > 16 {
			v = appendErrorf(v, "targetRefs must contain at most 16 entries")
		}
		for _, ref := range spec.TargetRefs {
			if ref == nil {
				v = appendErrorf(v, "targetRefs entries must not be null")
				continue
			}
			if ref.Name == "" || utf8.RuneCountInString(ref.Name) > 253 {
				v = appendErrorf(v, "targetRef name must contain between 1 and 253 characters")
			}
			if ref.Namespace != "" {
				v = appendErrorf(v, "cross namespace referencing is not supported")
			}
			service := ref.Kind == "Service" && (ref.Group == "" || ref.Group == "core")
			gateway := ref.Kind == "Gateway" && ref.Group == "gateway.networking.k8s.io"
			if !service && !gateway {
				v = appendErrorf(v, "targetRefs must reference a Kubernetes ingress Gateway or Service")
			}
		}
		if len(spec.PortLevelSettings) > 256 {
			v = appendErrorf(v, "portLevelSettings must contain at most 256 entries")
		}
		ports := sets.New[uint32]()
		for _, port := range spec.PortLevelSettings {
			if port == nil {
				v = appendErrorf(v, "portLevelSettings entries must not be null")
				continue
			}
			if port.Port == nil {
				v = appendErrorf(v, "port is required in portLevelSettings")
			} else {
				number := port.Port.Number
				v = AppendValidation(v, agent.ValidatePort(int(number)))
				if ports.Contains(number) {
					v = appendErrorf(v, "portLevelSettings must have unique port numbers")
				}
				ports.Insert(number)
			}
			v = AppendValidation(v, validateInboundHTTPSettings(port.Http))
		}
		v = AppendValidation(v, validateInboundHTTPSettings(spec.Http))
		return v.Unwrap()
	})

func validateInboundHTTPSettings(http *networking.HTTPSettings) (v Validation) {
	compressors := http.GetCompression().GetResponse().GetCompressors()
	if len(compressors) > 3 {
		v = appendErrorf(v, "compressors must contain at most 3 entries")
	}
	algorithms := sets.New[string]()
	for _, compressor := range compressors {
		if compressor == nil {
			v = appendErrorf(v, "compressor entries must not be null")
			continue
		}
		var algorithm string
		switch codec := compressor.CompressorConfig.(type) {
		case *networking.Compressor_Gzip:
			algorithm = "gzip"
			if codec == nil || codec.Gzip == nil {
				v = appendErrorf(v, "gzip settings must not be null")
				break
			}
			v = AppendValidation(v,
				validateCompressionRange("gzip.compressionLevel", codec.Gzip.CompressionLevel, 1, 9),
				validateCompressionRange("gzip.windowBits", codec.Gzip.WindowBits, 9, 15),
				validateCompressionRange("gzip.memoryLevel", codec.Gzip.MemoryLevel, 1, 9),
				validateCompressionRange("gzip.chunkSize", codec.Gzip.ChunkSize, 4096, 65536))
		case *networking.Compressor_Brotli:
			algorithm = "brotli"
			if codec == nil || codec.Brotli == nil {
				v = appendErrorf(v, "brotli settings must not be null")
				break
			}
			v = AppendValidation(v,
				validateCompressionRange("brotli.quality", codec.Brotli.Quality, 0, 11),
				validateCompressionRange("brotli.windowBits", codec.Brotli.WindowBits, 10, 24),
				validateCompressionRange("brotli.inputBlockBits", codec.Brotli.InputBlockBits, 16, 24),
				validateCompressionRange("brotli.chunkSize", codec.Brotli.ChunkSize, 4096, 65536))
		case *networking.Compressor_Zstd:
			algorithm = "zstd"
			if codec == nil || codec.Zstd == nil {
				v = appendErrorf(v, "zstd settings must not be null")
				break
			}
			v = AppendValidation(v,
				validateCompressionRange("zstd.compressionLevel", codec.Zstd.CompressionLevel, 1, 22),
				validateCompressionRange("zstd.chunkSize", codec.Zstd.ChunkSize, 4096, 65536))
		default:
			v = appendErrorf(v, "exactly one of gzip, brotli or zstd must be set")
		}
		if algorithm != "" {
			if algorithms.Contains(algorithm) {
				v = appendErrorf(v, "compression algorithms must be unique")
			}
			algorithms.Insert(algorithm)
		}
	}
	return v
}

func validateCompressionRange(name string, value *wrapperspb.UInt32Value, minValue, maxValue uint32) error {
	if value != nil && (value.Value < minValue || value.Value > maxValue) {
		return fmt.Errorf("%s must be between %d and %d", name, minValue, maxValue)
	}
	return nil
}
