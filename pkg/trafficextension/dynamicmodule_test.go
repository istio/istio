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
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	dynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/dynamic_modules/v3"
	httpdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/dynamic_modules/v3"
	networkdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/dynamic_modules/v3"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	extensions "istio.io/api/extensions/v1alpha1"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pkg/model"
	"istio.io/istio/pkg/monitoring/monitortest"
	"istio.io/istio/pkg/test/util/assert"
)

func TestDynamicModulePlatform(t *testing.T) {
	var childRequests atomic.Int64
	reg := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/sha256:") || strings.Contains(r.URL.Path, "/blobs/") {
			childRequests.Add(1)
		}
		reg.ServeHTTP(w, r)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	image := func(arch string) v1.Image {
		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		if err := tw.WriteHeader(&tar.Header{Name: "plugin.so", Size: int64(len(arch)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(arch)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		img, err := mutate.AppendLayers(empty.Image, layer)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		cfg.OS, cfg.Architecture = "linux", arch
		img, err = mutate.ConfigFile(img, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	amd64, arm64 := image("amd64"), image("arm64")
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}})
	ref, err := name.ParseReference(host + "/modules:multi")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(ref, index); err != nil {
		t.Fatal(err)
	}
	desc, err := remote.Get(ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64", "s390x"} {
		t.Run(arch, func(t *testing.T) {
			img, err := nativeImage(desc, arch)
			if arch == "s390x" {
				if err == nil {
					t.Fatal("accepted missing architecture")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := extractDynamicModule(img)
			if err != nil || string(b) != arch {
				t.Fatalf("got %q, %v", b, err)
			}
		})
	}
	single, _ := name.ParseReference(host + "/modules:single")
	if err := remote.Write(single, amd64); err != nil {
		t.Fatal(err)
	}
	singleDesc, err := remote.Get(single)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nativeImage(singleDesc, "arm64"); err == nil {
		t.Fatal("accepted wrong single-image architecture")
	}
	missing, _ := name.ParseReference(host + "/modules:missing")
	if err := remote.Write(missing, empty.Image); err != nil {
		t.Fatal(err)
	}
	missingDesc, err := remote.Get(missing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nativeImage(missingDesc, "amd64"); err == nil {
		t.Fatal("accepted missing platform metadata")
	}
	// Revalidating a tag needs only the index digest. Resolve the host architecture on a cache miss.
	fetcher := &ImageFetcher{dynamicModule: true}
	before := childRequests.Load()
	fetch, digest, err := fetcher.PrepareFetch(ref.Name())
	if err != nil {
		t.Fatal(err)
	}
	if n := childRequests.Load() - before; n != 0 {
		t.Fatalf("resolving the tag issued %d child manifest or blob requests", n)
	}
	expected, err := index.Digest()
	if err != nil || digest != expected.Hex {
		t.Fatalf("index digest: got %s, want %s (%v)", digest, expected.Hex, err)
	}
	b, err := fetch()
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if err != nil || string(b) != runtime.GOARCH {
			t.Fatalf("got %q, %v", b, err)
		}
	} else if err == nil {
		t.Fatalf("accepted index without linux/%s", runtime.GOARCH)
	}
}

func TestDynamicModuleConfigSize(t *testing.T) {
	for _, size := range []int64{-1, maxDynamicModuleConfigSize + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			manifest, err := empty.Image.Manifest()
			if err != nil {
				t.Fatal(err)
			}
			manifest.Config.Size = size
			content, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/":
					w.WriteHeader(http.StatusOK)
				case "/v2/modules/manifests/test":
					w.Header().Set("Content-Type", string(types.OCIManifestSchema1))
					_, _ = w.Write(content)
				default:
					t.Errorf("unexpected registry request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			ref, err := name.ParseReference(strings.TrimPrefix(server.URL, "http://")+"/modules:test", name.Insecure)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := remote.Get(ref)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := nativeImage(desc, runtime.GOARCH); err == nil || !strings.Contains(err.Error(), "invalid dynamic module image config size") {
				t.Fatalf("expected invalid config size, got %v", err)
			}
		})
	}
}

type dynamicModuleCache struct {
	opts GetOptions
	url  string
	err  error
}

func (c *dynamicModuleCache) Get(url string, opts GetOptions) (string, error) {
	c.url, c.opts = url, opts
	return "/cache/module.so", c.err
}
func (*dynamicModuleCache) Cleanup() {}

// Without the ISTIO_META_ENABLE_DYNAMIC_MODULES opt-in, the agent refuses to fetch TrafficExtension
// DynamicModules, which carry the Istio envelope. DynamicModule configs without it, such as those added
// with an EnvoyFilter, keep passing through unchanged.
func TestDynamicModuleConversionRequiresOptIn(t *testing.T) {
	pluginConfig := protoconv.MessageToAny(newStruct(t, map[string]any{"key": "value"}))
	for _, tc := range []struct {
		name     string
		resource *anypb.Any
		rejected bool
		result   string
	}{
		{
			name: "TrafficExtension",
			resource: dynamicModuleResource(false, remoteModuleSource("oci://registry/module:v1"),
				moduleEnvelope(t, model.DynamicModuleConfigEnvelope{FilterConfig: pluginConfig, ResourceVersion: "1"})),
			rejected: true,
			result:   dynamicModulesDisabled,
		},
		{
			name:     "EnvoyFilter local module",
			resource: dynamicModuleResource(true, localModuleSource("/opt/module.so"), pluginConfig),
			result:   noRemoteLoad,
		},
		{
			name:     "EnvoyFilter remote module",
			resource: dynamicModuleResource(false, remoteModuleSource("https://example.com/module.so"), pluginConfig),
			result:   noRemoteLoad,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &dynamicModuleCache{}
			metrics := monitortest.New(t)
			resources := []*anypb.Any{tc.resource}
			err := MaybeConvertExtensionConfig(resources, cache, false)
			if tc.rejected != errors.Is(err, errDynamicModulesDisabled) {
				t.Fatalf("want rejected=%v, got %v", tc.rejected, err)
			}
			if !tc.rejected {
				assert.NoError(t, err)
			}
			assert.Equal(t, cache.url, "")
			assert.Equal(t, resources[0], tc.resource)
			metrics.Assert(trafficExtensionConfigConversionCount.Name(),
				map[string]string{"result": tc.result, "extension_type": dynamicModuleExtensionType}, monitortest.Exactly(1))
		})
	}
}

func TestDynamicModuleConversion(t *testing.T) {
	const moduleURL = "oci://registry/module:v1"
	pluginConfig := protoconv.MessageToAny(newStruct(t, map[string]any{"key": "value"}))
	envelope := moduleEnvelope(t, model.DynamicModuleConfigEnvelope{
		FilterConfig: pluginConfig, PullSecret: []byte("secret"), PullSecretRequired: true,
		PullPolicy: extensions.PullPolicy_Always.String(), ResourceVersion: "42",
	})
	source := remoteModuleSource(moduleURL)
	source.GetRemote().Sha256 = "checksum"
	for _, network := range []bool{false, true} {
		t.Run(fmt.Sprintf("network=%t", network), func(t *testing.T) {
			resource := dynamicModuleResource(network, source, envelope)
			// Parsing leaves both the envelope and the rest of the filter intact.
			original := &core.TypedExtensionConfig{}
			assert.NoError(t, resource.UnmarshalTo(original))
			filter, err := original.TypedConfig.UnmarshalNew()
			assert.NoError(t, err)
			parsed, _, err := tryUnmarshal(resource)
			assert.NoError(t, err)
			if parsed == nil {
				t.Fatal("missing parsed filter")
			}
			assert.Equal(t, parsed.filter, filter)
			assert.Equal(t, parsed.config, original)

			cache := &dynamicModuleCache{}
			metrics := monitortest.New(t)
			resources := []*anypb.Any{resource}
			assert.NoError(t, MaybeConvertExtensionConfig(resources, cache, true))
			metrics.Assert(trafficExtensionConfigConversionCount.Name(),
				map[string]string{"result": conversionSuccess, "extension_type": dynamicModuleExtensionType}, monitortest.Exactly(1))
			assert.Equal(t, cache.url, moduleURL)
			assert.Equal(t, cache.opts, GetOptions{
				DynamicModule: true, Checksum: "checksum", ResourceName: "test", ResourceVersion: "42",
				RequestTimeout: 30 * time.Second, PullSecret: []byte("secret"), PullPolicy: Always,
			})
			assert.Equal(t, resources[0], dynamicModuleResource(network, localModuleSource("/cache/module.so"), pluginConfig))

			metrics = monitortest.New(t)
			cache.err = errors.New("no matching architecture")
			resources = []*anypb.Any{resource}
			if err := MaybeConvertExtensionConfig(resources, cache, true); err == nil || !strings.Contains(err.Error(), cache.err.Error()) {
				t.Fatalf("expected NACK for missing architecture, got %v", err)
			}
			metrics.Assert(trafficExtensionConfigConversionCount.Name(),
				map[string]string{"result": fetchFailure, "extension_type": dynamicModuleExtensionType}, monitortest.Exactly(1))
			metrics.Assert(trafficExtensionConfigConversionCount.Name(),
				map[string]string{"result": conversionSuccess, "extension_type": dynamicModuleExtensionType}, monitortest.Exactly(0))
		})
	}
}

func TestDynamicModuleCacheIsolation(t *testing.T) {
	wasm := cacheKey{moduleKey: moduleKey{name: "oci://test/module", checksum: "abc"}, downloadURL: "oci://test/module:v1"}
	dynamic := wasm
	dynamic.dynamicModule = true
	if wasm.checksumURL() == dynamic.checksumURL() {
		t.Fatal("cache keys collide")
	}
	path, err := getModulePath(t.TempDir(), dynamic)
	if err != nil || !strings.HasSuffix(path, ".so") {
		t.Fatal(fmt.Sprint(path, err))
	}
}

// testDynamicModuleBinary returns a minimal shared library ELF header for the host architecture,
// or nil when the fixture does not support it.
func testDynamicModuleBinary() []byte {
	machine, ok := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]
	if !ok {
		return nil
	}
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(b[16:], uint16(elf.ET_DYN))
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[52:], 64)
	return b
}

func TestDynamicModuleHTTPCache(t *testing.T) {
	b := testDynamicModuleBinary()
	if b == nil {
		t.Skip("ELF test fixture supports amd64 and arm64")
	}
	if !isValidDynamicModule(b) {
		t.Fatal("invalid ELF fixture")
	}
	if isValidDynamicModule(b[:len(b)-1]) {
		t.Fatal("accepted truncated ELF header")
	}
	for _, tc := range []struct {
		name   string
		offset int
		value  byte
	}{
		{"magic", 0, 0},
		{"class", elf.EI_CLASS, byte(elf.ELFCLASS32)},
		{"byte order", elf.EI_DATA, byte(elf.ELFDATA2MSB)},
		{"ident version", elf.EI_VERSION, 0},
		{"object type", 16, byte(elf.ET_EXEC)},
		{"header version", 20, 0},
	} {
		header := bytes.Clone(b)
		header[tc.offset] = tc.value
		if isValidDynamicModule(header) {
			t.Errorf("accepted ELF with wrong %s", tc.name)
		}
	}
	digest := sha256.Sum256(b)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(b) }))
	defer server.Close()
	metrics := monitortest.New(t)
	cache := NewLocalFileCache(t.TempDir(), defaultOptions())
	defer cache.Cleanup()
	opts := GetOptions{DynamicModule: true, Checksum: hex.EncodeToString(digest[:]), RequestTimeout: time.Second}
	path, err := cache.Get(server.URL+"/module.so", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, ".so") {
		t.Fatal(path)
	}
	stored, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(stored, b) {
		t.Fatal("incorrect library cached", err)
	}
	// A cached native library must not satisfy a Wasm request for the same URL and digest.
	opts.DynamicModule = false
	if _, err := cache.Get(server.URL+"/module.so", opts); err == nil {
		t.Fatal("native library used as Wasm")
	}
	opts.DynamicModule = true
	opts.Checksum = strings.Repeat("0", 64)
	if _, err := cache.Get(server.URL+"/module.so", opts); err == nil {
		t.Fatal("accepted checksum mismatch")
	}
	other := elf.EM_X86_64
	if elf.Machine(binary.LittleEndian.Uint16(b[18:])) == other {
		other = elf.EM_AARCH64
	}
	binary.LittleEndian.PutUint16(b[18:], uint16(other))
	if isValidDynamicModule(b) {
		t.Fatal("accepted foreign architecture ELF")
	}
	metrics.Assert(trafficExtensionRemoteFetchCount.Name(),
		map[string]string{"extension_type": dynamicModuleExtensionType, "result": fetchSuccess}, monitortest.Exactly(1))
	metrics.Assert(trafficExtensionRemoteFetchCount.Name(),
		map[string]string{"extension_type": dynamicModuleExtensionType, "result": checksumMismatch}, monitortest.Exactly(1))
	metrics.Assert(trafficExtensionRemoteFetchCount.Name(),
		map[string]string{"extension_type": wasmExtensionType, "result": fetchFailure}, monitortest.Exactly(1))
}

func remoteModuleSource(uri string) *core.AsyncDataSource {
	return &core.AsyncDataSource{Specifier: &core.AsyncDataSource_Remote{Remote: &core.RemoteDataSource{
		HttpUri: &core.HttpUri{Uri: uri},
	}}}
}

func localModuleSource(filename string) *core.AsyncDataSource {
	return &core.AsyncDataSource{Specifier: &core.AsyncDataSource_Local{Local: &core.DataSource{
		Specifier: &core.DataSource_Filename{Filename: filename},
	}}}
}

func moduleEnvelope(t *testing.T, envelope model.DynamicModuleConfigEnvelope) *anypb.Any {
	t.Helper()
	config, err := envelope.ToAny()
	assert.NoError(t, err)
	return config
}

func dynamicModuleResource(network bool, source *core.AsyncDataSource, filterConfig *anypb.Any) *anypb.Any {
	module := &dynamic.DynamicModuleConfig{Module: source, DoNotClose: true, MetricsNamespace: "test"}
	var filter proto.Message = &httpdynamic.DynamicModuleFilter{DynamicModuleConfig: module, FilterName: "test", FilterConfig: filterConfig}
	if network {
		filter = &networkdynamic.DynamicModuleNetworkFilter{DynamicModuleConfig: module, FilterName: "test", FilterConfig: filterConfig}
	}
	return protoconv.MessageToAny(buildAnyExtensionConfig("test", filter))
}

// Local sources and plugin-owned configs pass through. Invalid agent envelopes are rejected before fetching.
func TestDynamicModuleWithoutFetch(t *testing.T) {
	source := remoteModuleSource("oci://registry/module:v1")
	pluginConfig := protoconv.MessageToAny(&structpb.Struct{})
	envelope := moduleEnvelope(t, model.DynamicModuleConfigEnvelope{
		FilterConfig: pluginConfig, PullSecret: []byte("credentials"), ResourceVersion: "42",
	})
	// A TypedStruct with a plugin-owned type URL may have the exact same fields as our envelope.
	custom := &udpa.TypedStruct{}
	assert.NoError(t, envelope.UnmarshalTo(custom))
	custom.TypeUrl = "type.googleapis.com/example.CustomFilterConfig"

	for _, tc := range []struct {
		name      string
		source    *core.AsyncDataSource
		config    *anypb.Any
		wantError string
	}{
		{name: "local file", source: localModuleSource("/opt/filters/module.so"), config: pluginConfig},
		{name: "empty local data source", source: &core.AsyncDataSource{Specifier: &core.AsyncDataSource_Local{Local: &core.DataSource{}}}, config: pluginConfig},
		{name: "nil config", source: source},
		{name: "plain struct", source: source, config: protoconv.MessageToAny(custom.Value)},
		{name: "custom TypedStruct", source: source, config: protoconv.MessageToAny(custom)},
		{name: "custom Any", source: source, config: &anypb.Any{TypeUrl: custom.TypeUrl, Value: []byte("custom plugin config")}},
		{
			name: "missing pull secret", source: source, config: moduleEnvelope(t, model.DynamicModuleConfigEnvelope{PullSecretRequired: true}),
			wantError: "missing dynamic module image pull secret",
		},
		{
			name: "malformed envelope", source: source, config: protoconv.MessageToAny(&udpa.TypedStruct{TypeUrl: model.DynamicModuleTransportType}),
			wantError: "missing dynamic module envelope",
		},
		{name: "missing source", config: envelope, wantError: "no remote and local load"},
		{
			name: "missing URI", source: &core.AsyncDataSource{Specifier: &core.AsyncDataSource_Remote{Remote: &core.RemoteDataSource{}}},
			config: envelope, wantError: "missing dynamic module remote URI",
		},
		{name: "empty URI", source: remoteModuleSource(""), config: envelope, wantError: "missing dynamic module remote URI"},
	} {
		for _, network := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/network=%t", tc.name, network), func(t *testing.T) {
				resource := dynamicModuleResource(network, tc.source, tc.config)
				parsed, _, err := tryUnmarshal(resource)
				if tc.source == nil {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, parsed == nil, tc.source.GetLocal() != nil, "only local sources bypass parsing")
				}
				resources := []*anypb.Any{proto.CloneOf(resource)}
				cache := &dynamicModuleCache{}
				err = MaybeConvertExtensionConfig(resources, cache, true)
				if tc.wantError == "" {
					assert.NoError(t, err)
				} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
				}
				assert.Equal(t, cache.url, "", "unexpected module fetch")
				assert.Equal(t, resources[0], resource, "agent modified the original filter")
			})
		}
	}
}
