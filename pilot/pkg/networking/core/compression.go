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

package core

import (
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	brotli "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/brotli/compressor/v3"
	gzip "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/gzip/compressor/v3"
	zstd "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/zstd/compressor/v3"
	compressor "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/compressor/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	api "istio.io/api/networking/v1alpha1"
	"istio.io/istio/pilot/pkg/util/protoconv"
)

// buildHTTPCompressors preserves list order for native wildcard negotiation.
// All filters must capture Accept-Encoding before the last filter removes it.
func buildHTTPCompressors(response *api.CompressionSettings_Response) []*hcm.HttpFilter {
	var filters []*hcm.HttpFilter
	for i, settings := range response.GetCompressors() {
		var library proto.Message
		var codec string
		switch algorithm := settings.GetCompressorConfig().(type) {
		case *api.Compressor_Gzip:
			codec = "gzip"
			level := gzip.Gzip_DEFAULT_COMPRESSION
			if configured := algorithm.Gzip.GetCompressionLevel(); configured != nil && configured.Value != 6 {
				level = gzip.Gzip_CompressionLevel(configured.Value)
			}
			library = &gzip.Gzip{
				CompressionLevel: level,
				WindowBits:       algorithm.Gzip.GetWindowBits(),
				MemoryLevel:      algorithm.Gzip.GetMemoryLevel(),
				ChunkSize:        algorithm.Gzip.GetChunkSize(),
			}
		case *api.Compressor_Brotli:
			codec = "brotli"
			library = &brotli.Brotli{
				Quality:        algorithm.Brotli.GetQuality(),
				WindowBits:     algorithm.Brotli.GetWindowBits(),
				InputBlockBits: algorithm.Brotli.GetInputBlockBits(),
				ChunkSize:      algorithm.Brotli.GetChunkSize(),
			}
		case *api.Compressor_Zstd:
			codec = "zstd"
			library = &zstd.Zstd{
				CompressionLevel: algorithm.Zstd.GetCompressionLevel(),
				ChunkSize:        algorithm.Zstd.GetChunkSize(),
			}
		default:
			continue
		}
		minimum := settings.GetMinContentLength()
		if minimum == nil {
			minimum = wrapperspb.UInt32(500)
		}
		var contentTypes []*matcher.StringMatcher
		for _, contentType := range settings.GetContentType() {
			contentTypes = append(contentTypes, &matcher.StringMatcher{
				MatchPattern: &matcher.StringMatcher_Exact{Exact: contentType},
				IgnoreCase:   true,
			})
		}
		cfg := &compressor.Compressor{
			CompressorLibrary: &core.TypedExtensionConfig{
				Name:        "envoy.compression." + codec + ".compressor",
				TypedConfig: protoconv.MessageToAny(library),
			},
			ResponseDirectionConfig: &compressor.Compressor_ResponseDirectionConfig{
				CommonConfig: &compressor.Compressor_CommonDirectionConfig{
					MinContentLength:   minimum,
					ContentTypeMatcher: contentTypes,
				},
				DisableOnEtagHeader: response.GetDisableOnEtag().GetValue(),
				RemoveAcceptEncodingHeader: i == len(response.Compressors)-1 &&
					(response.RemoveAcceptEncodingHeader == nil || response.RemoveAcceptEncodingHeader.Value),
			},
		}
		filters = append(filters, &hcm.HttpFilter{
			Name:       "envoy.filters.http.compressor." + codec,
			ConfigType: &hcm.HttpFilter_TypedConfig{TypedConfig: protoconv.MessageToAny(cfg)},
		})
	}
	return filters
}
