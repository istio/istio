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
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/docker/cli/cli/config/configfile"
	dtypes "github.com/docker/cli/cli/config/types"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/hashicorp/go-multierror"

	"istio.io/istio/pilot/pkg/features"
)

// This file implements the fetcher of "Wasm Image Specification" compatible container images.
// The spec is here https://github.com/solo-io/wasm/blob/master/spec/README.md.
// Basically, this supports fetching and unpackaging three types of container images containing a Wasm binary.

type ImageFetcherOption struct {
	DynamicModule bool
	// TODO(mathetake) Add signature verification stuff.
	PullSecret []byte
	Insecure   bool
}

func (o *ImageFetcherOption) useDefaultKeyChain() bool {
	return o.PullSecret == nil
}

func (o ImageFetcherOption) String() string {
	if o.PullSecret == nil {
		return fmt.Sprintf("{Insecure: %v}", o.Insecure)
	}
	return fmt.Sprintf("{Insecure: %v, PullSecret: <redacted>}", o.Insecure)
}

type ImageFetcher struct {
	dynamicModule bool
	fetchOpts     []remote.Option
	// allowInsecureHTTPDowngrade mirrors ImageFetcherOption.Insecure: whether the operator has
	// explicitly allowlisted this registry (via TRAFFIC_EXTENSION_INSECURE_REGISTRIES) to be accessed without
	// transport security. This is what gates PrepareFetch's HTTPS-to-HTTP retry.
	allowInsecureHTTPDowngrade bool
}

// ssrfProtectionTransport wraps http.RoundTripper to block SSRF via bearer realm
type ssrfProtectionTransport struct {
	inner http.RoundTripper
}

func (t *ssrfProtectionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}

	// check 401 responses for malicious WWW-Authenticate realm
	// check ALL headers as the server can return multiple, and library might use any
	if resp.StatusCode == http.StatusUnauthorized {
		for _, auth := range resp.Header.Values("WWW-Authenticate") {
			if err := validateAllRealms(auth); err != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("rejected unsafe bearer realm: %w", err)
			}
		}
	}

	return resp, nil
}

// validateAllRealms checks all realm parameters in a WWW-Authenticate header.
// in case of multiple challenges - validate all of them.
func validateAllRealms(wwwAuth string) error {
	// find all realm="..." occurrences
	remaining := wwwAuth
	for {
		idx := strings.Index(remaining, "realm=\"")
		if idx == -1 {
			break
		}
		remaining = remaining[idx+7:] // skip 'realm="'

		end := strings.Index(remaining, "\"")
		if end == -1 {
			break
		}
		realm := remaining[:end]
		remaining = remaining[end+1:]

		if err := validateRealmURL(realm); err != nil {
			return err
		}
	}
	return nil
}

func validateRealmURL(realm string) error {
	u, err := url.Parse(realm)
	if err != nil {
		return fmt.Errorf("invalid realm URL: %w", err)
	}

	// block non-http schemes (file://, gopher://, dict://, etc)
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("realm scheme %q not allowed", u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("realm missing host")
	}

	// block known cloud metadata DNS names
	if host == "metadata.google.internal" {
		return fmt.Errorf("realm targets cloud metadata service")
	}

	// block localhost DNS name (ParseIP returns nil for hostnames)
	if host == "localhost" {
		return fmt.Errorf("realm targets localhost")
	}

	// block private, loopback, and link-local IP ranges
	// covers 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 (private)
	// covers 127.0.0.0/8, ::1 (loopback)
	// covers 169.254.0.0/16, fe80::/10 (link-local, includes cloud metadata 169.254.169.254)
	ip := net.ParseIP(host)
	if ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
		return fmt.Errorf("realm targets private/loopback/link-local IP")
	}

	return nil
}

func NewImageFetcher(ctx context.Context, opt ImageFetcherOption) *ImageFetcher {
	fetchOpts := make([]remote.Option, 0, 2)
	// TODO(mathetake): have "Anonymous" option?
	if opt.useDefaultKeyChain() {
		// Note that default key chain reads the docker config from DOCKER_CONFIG
		// so must set the envvar when reaching this branch is expected.
		fetchOpts = append(fetchOpts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	} else {
		fetchOpts = append(fetchOpts, remote.WithAuthFromKeychain(&wasmKeyChain{data: opt.PullSecret}))
	}

	// Always clone rather than mutating the shared package-level remote.DefaultTransport.
	t := remote.DefaultTransport.(*http.Transport).Clone()
	if opt.Insecure {
		// nolint: gosec
		// This is only when a user explicitly sets a flag to enable insecure mode
		t.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: opt.Insecure,
		}
	}
	// Block SSRF at the dial level: go-containerregistry's own CheckRedirect only rejects
	// redirects to an IP-literal in a private/loopback/link-local range, and explicitly allows
	// redirects to a hostname that resolves to one (e.g. metadata.google.internal). Checking the
	// resolved IP at dial time closes that gap for every request this fetcher makes, including
	// the bearer token fetch and any redirect hop, regardless of what the Location header names.
	t.DialContext = extensionDialContext()
	var transport http.RoundTripper = t

	// wrap transport with SSRF protection for CVE-pending bearer realm vulnerability
	fetchOpts = append(fetchOpts, remote.WithTransport(&ssrfProtectionTransport{inner: transport}))

	return &ImageFetcher{
		fetchOpts:                  append(fetchOpts, remote.WithContext(ctx)),
		dynamicModule:              opt.DynamicModule,
		allowInsecureHTTPDowngrade: opt.Insecure,
	}
}

// shouldRetryPlaintext reports whether PrepareFetch may retry a failed HTTPS fetch over
// plaintext HTTP. The registry is untrusted input: a MITM or attacker-controlled registry
// can trigger arbitrary error strings on the HTTPS attempt, so fetchErr alone must never be
// sufficient to authorize a transport downgrade. Retrying is only safe for a registry the
// operator has already, out of band, declared acceptable to speak to insecurely (allowInsecureHTTPDowngrade).
func shouldRetryPlaintext(allowInsecureHTTPDowngrade bool, fetchErr error) bool {
	return allowInsecureHTTPDowngrade && fetchErr != nil && strings.Contains(fetchErr.Error(), "server gave HTTP response")
}

// PrepareFetch is the entrypoint for fetching Wasm binary from Wasm Image Specification compatible images.
// Wasm binary is not fetched immediately, but returned by `binaryFetcher` function, which is returned by PrepareFetch.
// By this way, we can have another chance to check cache with `actualDigest` without downloading the OCI image.
func (o *ImageFetcher) PrepareFetch(url string) (binaryFetcher func() ([]byte, error), actualDigest string, err error) {
	ref, err := name.ParseReference(url)
	if err != nil {
		err = fmt.Errorf("could not parse url in image reference: %v", err)
		return binaryFetcher, actualDigest, err
	}
	trafficextensionLog.Infof("fetching image %s from registry %s with tag %s", ref.Context().RepositoryStr(),
		ref.Context().RegistryStr(), ref.Identifier())

	// Fallback to a plaintext HTTP request, inspired by helm's registry client
	// (https://github.com/helm/helm/blob/12f1bc0acdeb675a8c50a78462ed3917fb7b2e37/pkg/registry/client.go#L594).
	// Only retried when shouldRetryPlaintext allows it - i.e. for a registry the operator has
	// already allowlisted as insecure, never on the base of the registry's response alone.
	desc, err := remote.Get(ref, o.fetchOpts...)
	if shouldRetryPlaintext(o.allowInsecureHTTPDowngrade, err) {
		trafficextensionLog.Infof("fetching image with plain text from %s", url)
		ref, err = name.ParseReference(url, name.Insecure)
		if err == nil {
			desc, err = remote.Get(ref, o.fetchOpts...)
		}
	}

	if err != nil {
		err = fmt.Errorf("could not fetch manifest: %v", err)
		return binaryFetcher, actualDigest, err
	}

	// Select native modules explicitly; the registry library otherwise defaults to linux/amd64.
	digest := desc.Digest.Hex
	var img v1.Image
	if o.dynamicModule {
		img, err = nativeImage(desc, runtime.GOARCH)
	} else {
		img, err = desc.Image()
	}
	if err != nil {
		err = fmt.Errorf("could not fetch image: %v", err)
		return binaryFetcher, actualDigest, err
	}

	// Check Manifest's digest if expManifestDigest is not empty.
	d, _ := img.Digest()
	actualDigest = d.Hex
	if o.dynamicModule {
		actualDigest = digest
	}
	binaryFetcher = func() ([]byte, error) {
		if o.dynamicModule {
			return extractDynamicModule(img)
		}
		manifest, err := img.Manifest()
		if err != nil {
			return nil, fmt.Errorf("could not retrieve manifest: %v", err)
		}

		if manifest.MediaType == types.DockerManifestSchema2 {
			// This case, assume we have docker images with "application/vnd.docker.distribution.manifest.v2+json"
			// as the manifest media type. Note that the media type of manifest is Docker specific and
			// all OCI images would have an empty string in .MediaType field.
			ret, err := extractDockerImage(img)
			if err != nil {
				return nil, fmt.Errorf("could not extract Wasm file from the image as Docker container %v", err)
			}
			return ret, nil
		}

		// We try to parse it as the "compat" variant image with a single "application/vnd.oci.image.layer.v1.tar+gzip" layer.
		ret, errCompat := extractOCIStandardImage(img)
		if errCompat == nil {
			return ret, nil
		}

		// Otherwise, we try to parse it as the *oci* variant image with custom artifact media types.
		ret, errOCI := extractOCIArtifactImage(img)
		if errOCI == nil {
			return ret, nil
		}

		// We failed to parse the image in any format, so wrap the errors and return.
		return nil, fmt.Errorf("the given image is in invalid format as an OCI image: %v",
			multierror.Append(err,
				fmt.Errorf("could not parse as compat variant: %v", errCompat),
				fmt.Errorf("could not parse as oci variant: %v", errOCI),
			),
		)
	}
	return binaryFetcher, actualDigest, err
}

// extractDockerImage extracts the Wasm binary from the
// *compat* variant Wasm image with the standard Docker media type: application/vnd.docker.image.rootfs.diff.tar.gzip.
// https://github.com/solo-io/wasm/blob/master/spec/spec-compat.md#specification
func extractDockerImage(img v1.Image) ([]byte, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("could not fetch layers: %v", err)
	}

	// The image must have at least one layer.
	if len(layers) == 0 {
		return nil, errors.New("number of layers must be greater than zero")
	}

	layer := layers[len(layers)-1]
	mt, err := layer.MediaType()
	if err != nil {
		return nil, fmt.Errorf("could not get media type: %v", err)
	}

	// Media type must be application/vnd.docker.image.rootfs.diff.tar.gzip.
	if mt != types.DockerLayer {
		return nil, fmt.Errorf("invalid media type %s (expect %s)", mt, types.DockerLayer)
	}

	r, err := layer.Compressed()
	if err != nil {
		return nil, fmt.Errorf("could not get layer content: %v", err)
	}
	defer r.Close()

	ret, err := extractWasmPluginBinary(r)
	if err != nil {
		return nil, fmt.Errorf("could not extract wasm binary: %v", err)
	}
	return ret, nil
}

// extractOCIStandardImage extracts the Wasm binary from the
// *compat* variant Wasm image with the standard OCI media type: application/vnd.oci.image.layer.v1.tar+gzip.
// https://github.com/solo-io/wasm/blob/master/spec/spec-compat.md#specification
func extractOCIStandardImage(img v1.Image) ([]byte, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("could not fetch layers: %v", err)
	}

	// The image must have at least one layer.
	if len(layers) == 0 {
		return nil, fmt.Errorf("number of layers must be greater than zero")
	}

	layer := layers[len(layers)-1]
	mt, err := layer.MediaType()
	if err != nil {
		return nil, fmt.Errorf("could not get media type: %v", err)
	}

	// Check if the layer is "application/vnd.oci.image.layer.v1.tar+gzip".
	if types.OCILayer != mt {
		return nil, fmt.Errorf("invalid media type %s (expect %s)", mt, types.OCILayer)
	}

	r, err := layer.Compressed()
	if err != nil {
		return nil, fmt.Errorf("could not get layer content: %v", err)
	}
	defer r.Close()

	ret, err := extractWasmPluginBinary(r)
	if err != nil {
		return nil, fmt.Errorf("could not extract wasm binary: %v", err)
	}
	return ret, nil
}

// Extracts the Wasm plugin binary named "plugin.wasm" in a given reader for tar.gz.
// This is only used for *compat* variant.
func extractWasmPluginBinary(r io.Reader) ([]byte, error) {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("failed to parse layer as tar.gz: %v", err)
	}

	// The target file name for Wasm binary.
	// https://github.com/solo-io/wasm/blob/master/spec/spec-compat.md#specification
	const wasmPluginFileName = "plugin.wasm"

	// Search for the file walking through the archive.

	tr := tar.NewReader(io.LimitReader(gr, features.MaxWasmBinarySizeBytes))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}

		if filepath.Base(h.Name) == wasmPluginFileName {
			// archive/tar only rejects a negative Size for regular files, so a header-only
			// entry can declare any size. Bound it before it is used as an allocation size.
			if h.Size < 0 || h.Size > features.MaxWasmBinarySizeBytes {
				return nil, fmt.Errorf("%s declares an invalid size %d", wasmPluginFileName, h.Size)
			}

			ret := make([]byte, h.Size)
			_, err := io.ReadFull(tr, ret)
			if err != nil {
				return nil, fmt.Errorf("failed to read %s: %v", wasmPluginFileName, err)
			}
			return ret, nil
		}
	}
	return nil, fmt.Errorf("%s not found in the archive", wasmPluginFileName)
}

// extractOCIArtifactImage extracts the Wasm binary from the
// *oci* variant Wasm image: https://github.com/solo-io/wasm/blob/master/spec/spec.md#format
func extractOCIArtifactImage(img v1.Image) ([]byte, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("could not fetch layers: %v", err)
	}

	// The image must be two-layered.
	if len(layers) != 2 {
		return nil, fmt.Errorf("number of layers must be 2 but got %d", len(layers))
	}

	// The layer type of the Wasm binary itself in *oci* variant.
	const wasmLayerMediaType = "application/vnd.module.wasm.content.layer.v1+wasm"

	// Find the target layer walking through the layers.
	var layer v1.Layer
	for _, l := range layers {
		mt, err := l.MediaType()
		if err != nil {
			return nil, fmt.Errorf("could not retrieve the media type: %v", err)
		}
		if mt == wasmLayerMediaType {
			layer = l
			break
		}
	}

	if layer == nil {
		return nil, fmt.Errorf("could not find the layer of type %s", wasmLayerMediaType)
	}

	// Somehow go-containerregistry recognizes custom artifact layers as compressed ones,
	// while the Solo's Wasm layer is actually uncompressed and therefore
	// the content itself is a raw Wasm binary. So using "Uncompressed()" here result in errors
	// since internally it tries to umcompress it as gzipped blob.
	r, err := layer.Compressed()
	if err != nil {
		return nil, fmt.Errorf("could not get layer content: %v", err)
	}
	defer r.Close()

	// Just read it since the content is already a raw Wasm binary as mentioned above.
	ret, err := io.ReadAll(io.LimitReader(r, features.MaxWasmBinarySizeBytes))
	if err != nil {
		return nil, fmt.Errorf("could not extract wasm binary: %v", err)
	}
	return ret, nil
}

type wasmKeyChain struct {
	data []byte
}

// Resolve an image reference to a credential.
// The function code is borrowed from https://github.com/google/go-containerregistry/blob/v0.8.0/pkg/authn/keychain.go#L65,
// by making it take dockerconfigjson directly as bytes instead of reading from files.
func (k *wasmKeyChain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if bytes.Equal(k.data, []byte("null")) {
		// Filter out key chain with content "null" to prevent crash at underlying docker library.
		// Remove this check when https://github.com/docker/cli/pull/3434 is merged.
		return nil, fmt.Errorf("")
	}
	reader := bytes.NewReader(k.data)
	cf := configfile.ConfigFile{}
	if err := cf.LoadFromReader(reader); err != nil {
		return nil, err
	}
	key := target.RegistryStr()
	if key == name.DefaultRegistry {
		key = authn.DefaultAuthKey
	}
	cfg, err := cf.GetAuthConfig(key)
	if err != nil {
		return nil, err
	}

	empty := dtypes.AuthConfig{}
	if cfg == empty {
		return authn.Anonymous, nil
	}
	authConfig := authn.AuthConfig{
		Username:      cfg.Username,
		Password:      cfg.Password,
		Auth:          cfg.Auth,
		IdentityToken: cfg.IdentityToken,
		RegistryToken: cfg.RegistryToken,
	}
	return authn.FromConfig(authConfig), nil
}

// nativeImage rejects absent platform metadata and mismatches, including single manifests.
func nativeImage(desc *remote.Descriptor, arch string) (v1.Image, error) {
	var img v1.Image
	var err error
	if desc.MediaType.IsIndex() {
		index, e := desc.ImageIndex()
		if e != nil {
			return nil, e
		}
		manifest, e := index.IndexManifest()
		if e != nil {
			return nil, e
		}
		for _, candidate := range manifest.Manifests {
			if candidate.Platform != nil && candidate.Platform.OS == "linux" && candidate.Platform.Architecture == arch {
				img, err = index.Image(candidate.Digest)
				break
			}
		}
		if img == nil && err == nil {
			return nil, fmt.Errorf("no dynamic module image for linux/%s", arch)
		}
	} else {
		img, err = desc.Image()
	}
	if err != nil {
		return nil, err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	if cfg.OS != "linux" || cfg.Architecture != arch {
		return nil, fmt.Errorf("dynamic module image platform %s/%s does not match linux/%s", cfg.OS, cfg.Architecture, arch)
	}
	return img, nil
}

// Images package plugin.so in the final tar layer, analogous to Wasm's plugin.wasm.
func extractDynamicModule(img v1.Image) ([]byte, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	if len(layers) == 0 {
		return nil, fmt.Errorf("dynamic module image has no layers")
	}
	r, err := layers[len(layers)-1].Uncompressed()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, found, err := readDynamicModuleLayer(r)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("plugin.so not found in final image layer")
	}
	return b, nil
}

// readDynamicModuleLayer searches the layer for plugin.so, mirroring extractWasmPluginBinary.
func readDynamicModuleLayer(r io.Reader) ([]byte, bool, error) {
	const dynamicModuleFileName = "plugin.so"
	tr := tar.NewReader(io.LimitReader(r, features.MaxDynamicModuleBinarySizeBytes))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if filepath.Base(h.Name) != dynamicModuleFileName {
			continue
		}
		// archive/tar only rejects a negative Size for regular files, so a header-only
		// entry can declare any size. Bound it before it is used as an allocation size.
		if h.Size < 0 || h.Size > features.MaxDynamicModuleBinarySizeBytes {
			return nil, false, fmt.Errorf("%s declares an invalid size %d", dynamicModuleFileName, h.Size)
		}
		b := make([]byte, h.Size)
		if _, err := io.ReadFull(tr, b); err != nil {
			return nil, false, fmt.Errorf("failed to read %s: %v", dynamicModuleFileName, err)
		}
		return b, true, nil
	}
}
