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
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/util/sets"
)

const (
	// oci URL prefix
	ociURLPrefix = "oci://"

	// sha256 scheme prefix
	sha256SchemePrefix = "sha256:"
)

// Cache stores downloaded Wasm and DynamicModule binaries.
type Cache interface {
	Get(url string, opts GetOptions) (string, error)
	Cleanup()
}

// LocalFileCache stores downloaded Wasm and DynamicModule binaries as local files.
type LocalFileCache struct {
	wasmModules    map[moduleKey]*cacheEntry
	dynamicModules map[moduleKey]*cacheEntry
	// Map from tagged URL to checksum
	checksums map[string]*checksumEntry
	// http fetcher fetches Wasm module with HTTP get.
	httpFetcher *HTTPFetcher

	// directory path used to store Wasm module.
	dir string

	// mux is needed because stale Wasm module files will be purged periodically.
	mux sync.Mutex

	// option sets for configuring the cache.
	cacheOptions
	// stopChan currently is only used by test
	stopChan chan struct{}
}

var _ Cache = &LocalFileCache{}

type checksumEntry struct {
	checksum string
	// Keeps the resource version for each resource to deal with multiple resources pointing to the same image.
	resourceVersionByResource map[string]string
}

type moduleKey struct {
	// Identifier for the module. It should be neutral for the checksum.
	// e.g.) oci://docker.io/test@sha256:0123456789 is not allowed.
	//       oci://docker.io/test:latest (tagged form) is allowed.
	name     string
	checksum string
}

type cacheKey struct {
	moduleKey
	dynamicModule bool
	downloadURL   string
	// Resource name of WasmPlugin resource. This should be a fully-qualified name.
	resourceName string
	// Resource version of WasmPlugin resource. Even though PullPolicy is Always,
	// if there is no change of resource state, a cached entry is used instead of pulling newly.
	resourceVersion string
}

// cacheEntry contains information about a Wasm module cache entry.
type cacheEntry struct {
	// File path to the downloaded wasm modules.
	modulePath string
	// Last time that this local Wasm module is referenced.
	last time.Time
	// Set of URLs referencing this entry
	referencingURLs sets.String
}

type cacheOptions struct {
	Options
	allowAllInsecureRegistries bool
}

func (o cacheOptions) sanitize() cacheOptions {
	ret := cacheOptions{
		Options: defaultOptions(),
	}
	if o.InsecureRegistries != nil {
		ret.InsecureRegistries = o.InsecureRegistries
	}
	ret.allowAllInsecureRegistries = ret.InsecureRegistries.Contains("*")

	if o.PurgeInterval != 0 {
		ret.PurgeInterval = o.PurgeInterval
	}
	if o.ModuleExpiry != 0 {
		ret.ModuleExpiry = o.ModuleExpiry
	}
	if o.HTTPRequestTimeout != 0 {
		ret.HTTPRequestTimeout = o.HTTPRequestTimeout
	}
	if o.HTTPRequestMaxRetries != 0 {
		ret.HTTPRequestMaxRetries = o.HTTPRequestMaxRetries
	}

	return ret
}

func (o cacheOptions) allowInsecure(host string) bool {
	return o.allowAllInsecureRegistries || o.InsecureRegistries.Contains(host)
}

// NewLocalFileCache creates a cache that downloads and stores extension binaries locally.
func NewLocalFileCache(dir string, options Options) *LocalFileCache {
	trafficextensionLog.Debugf("LocalFileCache is created with the option\n%#v", options)

	cacheOptions := cacheOptions{Options: options}
	cache := &LocalFileCache{
		httpFetcher:    NewHTTPFetcher(options.HTTPRequestTimeout, options.HTTPRequestMaxRetries),
		wasmModules:    make(map[moduleKey]*cacheEntry),
		dynamicModules: make(map[moduleKey]*cacheEntry),
		checksums:      make(map[string]*checksumEntry),
		dir:            dir,
		cacheOptions:   cacheOptions.sanitize(),
		stopChan:       make(chan struct{}),
	}

	go func() {
		cache.purge()
	}()
	return cache
}

func moduleNameFromURL(fullURLStr string) string {
	if strings.HasPrefix(fullURLStr, ociURLPrefix) {
		if tag, err := name.ParseReference(fullURLStr[len(ociURLPrefix):]); err == nil {
			// Remove tag or sha
			return ociURLPrefix + tag.Context().Name()
		}
	}
	return fullURLStr
}

func shouldIgnoreResourceVersion(pullPolicy PullPolicy, u *url.URL) bool {
	switch pullPolicy {
	case Always:
		// When Always, pull a wasm module when the resource version is changed.
		return false
	case IfNotPresent:
		// When IfNotPresent, use the cached one regardless of the resource version.
		return true
	default:
		// Default is IfNotPresent except OCI images tagged with `latest`.
		return u.Scheme != "oci" || !strings.HasSuffix(u.Path, ":latest")
	}
}

func getModulePath(baseDir string, key cacheKey) (string, error) {
	sha := sha256.Sum256([]byte(key.name))
	hashedName := hex.EncodeToString(sha[:])
	moduleDir := filepath.Join(baseDir, hashedName)
	if err := os.Mkdir(moduleDir, 0o755); err != nil && !os.IsExist(err) {
		return "", err
	}
	return filepath.Join(moduleDir, fmt.Sprintf("%s%s", key.checksum, moduleSuffix(key.dynamicModule))), nil
}

// Get returns the path to the local extension binary.
func (c *LocalFileCache) Get(downloadURL string, opts GetOptions) (string, error) {
	// Construct extension cache key with downloading URL and provided checksum of the module.
	key := cacheKey{
		downloadURL:   downloadURL,
		dynamicModule: opts.DynamicModule,
		moduleKey: moduleKey{
			name:     moduleNameFromURL(downloadURL),
			checksum: opts.Checksum,
		},
		resourceName:    opts.ResourceName,
		resourceVersion: opts.ResourceVersion,
	}

	// The checksum must match the digest of an OCI URL. Check it before looking in the cache: a cached
	// module with the given checksum would otherwise be used without looking at the URL, while on a cold
	// cache the same configuration would be rejected after pulling the image.
	if opts.Checksum != "" {
		if digest := ociURLSHA256(downloadURL); digest != "" && digest != opts.Checksum {
			return "", fmt.Errorf("checksum %v does not match the digest %v in %s module URL %v",
				opts.Checksum, digest, moduleKind(opts.DynamicModule), downloadURL)
		}
	}

	entry, err := c.getOrFetch(key, opts)
	if err != nil {
		return "", err
	}

	return entry.modulePath, err
}

// ociURLSHA256 returns the hex-encoded sha256 digest of an OCI URL that references an image by digest,
// or "" if the URL is not such a reference.
func ociURLSHA256(downloadURL string) string {
	if !strings.HasPrefix(downloadURL, ociURLPrefix) {
		return ""
	}
	d, err := name.NewDigest(downloadURL[len(ociURLPrefix):])
	if err != nil {
		return ""
	}
	digest, found := strings.CutPrefix(d.DigestStr(), sha256SchemePrefix)
	if !found {
		return ""
	}
	return digest
}

func (c *LocalFileCache) getOrFetch(key cacheKey, opts GetOptions) (*cacheEntry, error) {
	u, err := url.Parse(key.downloadURL)
	if err != nil {
		return nil, fmt.Errorf("fail to parse %s module fetch url: %s, error: %v", moduleKind(opts.DynamicModule), key.downloadURL, err)
	}

	// First check if the cache entry is already downloaded and policy does not require to pull always.
	ce, checksum := c.getEntry(key, shouldIgnoreResourceVersion(opts.PullPolicy, u))
	if ce != nil {
		return ce, nil
	}
	key.checksum = checksum
	// Fetch the image now as it is not available in cache.
	var b []byte         // Byte array of Wasm binary.
	var dChecksum string // Hex-Encoded sha256 checksum of binary.
	var binaryFetcher func() ([]byte, error)
	insecure := c.allowInsecure(u.Host)

	ctx, cancel := context.WithTimeout(context.Background(), opts.RequestTimeout)
	defer cancel()
	switch u.Scheme {
	case "http", "https":
		// Download the module with http fetcher.
		b, err = c.httpFetcher.Fetch(ctx, key.downloadURL, insecure, maxBinarySize(opts.DynamicModule), opts.DynamicModule)
		if err != nil {
			incRemoteFetch(extensionTypeForModule(opts.DynamicModule), downloadFailure)
			return nil, err
		}

		// Get sha256 checksum and check if it is the same as provided one.
		sha := sha256.Sum256(b)
		dChecksum = hex.EncodeToString(sha[:])
	case "oci":
		imgFetcherOps := ImageFetcherOption{
			Insecure:      insecure,
			DynamicModule: opts.DynamicModule,
		}
		if opts.PullSecret != nil {
			imgFetcherOps.PullSecret = opts.PullSecret
		}
		trafficextensionLog.Debugf("fetching oci image from %s with options: %v", key.downloadURL, imgFetcherOps)
		fetcher := NewImageFetcher(ctx, imgFetcherOps)
		binaryFetcher, dChecksum, err = fetcher.PrepareFetch(u.Host + u.Path)
		if err != nil {
			incRemoteFetch(extensionTypeForModule(opts.DynamicModule), manifestFailure)
			return nil, fmt.Errorf("could not fetch %s OCI image: %v", moduleKind(opts.DynamicModule), err)
		}
	default:
		return nil, fmt.Errorf("unsupported %s module downloading URL scheme: %v", moduleKind(opts.DynamicModule), u.Scheme)
	}

	if key.checksum == "" {
		key.checksum = dChecksum
		// check again if the cache is having the checksum.
		if ce, _ := c.getEntry(key, true); ce != nil {
			return ce, nil
		}
	} else if dChecksum != key.checksum {
		incRemoteFetch(extensionTypeForModule(opts.DynamicModule), checksumMismatch)
		return nil, fmt.Errorf("module downloaded from %v has checksum %v, which does not match: %v", key.downloadURL, dChecksum, key.checksum)
	}

	if binaryFetcher != nil {
		b, err = binaryFetcher()
		if err != nil {
			incRemoteFetch(extensionTypeForModule(opts.DynamicModule), downloadFailure)
			return nil, fmt.Errorf("could not fetch %s binary: %v", moduleKind(opts.DynamicModule), err)
		}
	}

	if !isValidModule(opts.DynamicModule, b) {
		incRemoteFetch(extensionTypeForModule(opts.DynamicModule), fetchFailure)
		if opts.DynamicModule {
			return nil, fmt.Errorf("fetched DynamicModule binary from %s is not a shared library for linux/%s", key.downloadURL, runtime.GOARCH)
		}
		return nil, fmt.Errorf("fetched Wasm binary from %s is invalid", key.downloadURL)
	}

	incRemoteFetch(extensionTypeForModule(opts.DynamicModule), fetchSuccess)

	key.checksum = dChecksum
	return c.addEntry(key, b)
}

// Cleanup closes background Wasm module purge routine.
func (c *LocalFileCache) Cleanup() {
	close(c.stopChan)
}

func (c *LocalFileCache) updateChecksum(key cacheKey) bool {
	// If OCI URL having a tag or just http/https URL, we need to update checksum.
	needChecksumUpdate := !strings.HasPrefix(key.downloadURL, ociURLPrefix) || !strings.Contains(key.downloadURL, "@")
	if needChecksumUpdate {
		ce := c.checksums[key.checksumURL()]
		if ce == nil {
			ce = new(checksumEntry)
			ce.resourceVersionByResource = make(map[string]string)
			c.checksums[key.checksumURL()] = ce
		}
		ce.checksum = key.checksum
		ce.resourceVersionByResource[key.resourceName] = key.resourceVersion
	}
	return needChecksumUpdate
}

func (c *LocalFileCache) modulesForType(dynamicModule bool) map[moduleKey]*cacheEntry {
	if dynamicModule {
		return c.dynamicModules
	}
	return c.wasmModules
}

// addEntry adds a wasmModule to cache with cacheKey, writes the module to the local file system,
// and returns the created entry.
func (c *LocalFileCache) addEntry(key cacheKey, wasmModule []byte) (*cacheEntry, error) {
	c.mux.Lock()
	defer c.mux.Unlock()
	needChecksumUpdate := c.updateChecksum(key)

	// Check if the module has already been added. If so, avoid writing the file again.
	modules := c.modulesForType(key.dynamicModule)
	if ce, ok := modules[key.moduleKey]; ok {
		// Update last touched time.
		ce.last = time.Now()
		if needChecksumUpdate {
			ce.referencingURLs.Insert(key.checksumURL())
		}
		return ce, nil
	}

	modulePath, err := getModulePath(c.dir, key)
	if err != nil {
		return nil, err
	}
	// Materialize the Wasm module into a local file. Use checksum as name of the module.
	if err := os.WriteFile(modulePath, wasmModule, 0o644); err != nil {
		return nil, err
	}

	ce := cacheEntry{
		modulePath:      modulePath,
		last:            time.Now(),
		referencingURLs: sets.New[string](),
	}
	if needChecksumUpdate {
		ce.referencingURLs.Insert(key.checksumURL())
	}
	modules[key.moduleKey] = &ce
	c.recordCacheEntriesByType()
	return &ce, nil
}

// getEntry finds a cached module, and returns the found cache entry and its checksum.
func (c *LocalFileCache) getEntry(key cacheKey, ignoreResourceVersion bool) (*cacheEntry, string) {
	cacheHit := false

	c.mux.Lock()
	defer func() {
		c.mux.Unlock()
		incCacheLookup(extensionTypeForModule(key.dynamicModule), cacheHit)
	}()

	if len(key.checksum) == 0 {
		// If there is no checksum and the digest is suffixed in URL, use the digest.
		// For other digest schemes, give up on using the cache.
		key.checksum = ociURLSHA256(key.downloadURL)
	}

	if len(key.checksum) == 0 {
		// If no checksum, try the checksum cache.
		// If the image was pulled before, there should be a checksum of the most recently pulled image.
		if ce, found := c.checksums[key.checksumURL()]; found {
			if ignoreResourceVersion || key.resourceVersion == ce.resourceVersionByResource[key.resourceName] {
				// Update checksum
				key.checksum = ce.checksum
			}
			// Do not record the resource version here. It is recorded by updateChecksum once the module is
			// found in the cache or fetched. Recording it before a fetch would make a retry after a failed
			// pull with the same resource version reuse the previous module.
		}
	}

	if ce, ok := c.modulesForType(key.dynamicModule)[key.moduleKey]; ok {
		// Update last touched time.
		ce.last = time.Now()
		cacheHit = true
		c.updateChecksum(key)
		return ce, key.checksum
	}
	return nil, key.checksum
}

// purge periodically removes expired modules from disk and the cache.
func (c *LocalFileCache) purge() {
	ticker := time.NewTicker(c.PurgeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.mux.Lock()
			c.purgeExpiredModules(c.wasmModules, "Wasm")
			c.purgeExpiredModules(c.dynamicModules, "DynamicModule")
			c.recordCacheEntriesByType()
			c.mux.Unlock()
		case <-c.stopChan:
			// Currently this will only happen in test.
			return
		}
	}
}

// purgeExpiredModules removes expired entries while the caller holds c.mux.
func (c *LocalFileCache) purgeExpiredModules(modules map[moduleKey]*cacheEntry, kind string) {
	for key, entry := range modules {
		if !entry.expired(c.ModuleExpiry) {
			continue
		}
		if err := os.Remove(entry.modulePath); err != nil {
			trafficextensionLog.Errorf("failed to purge %s module %v: %v", kind, entry.modulePath, err)
			continue
		}
		for downloadURL := range entry.referencingURLs {
			delete(c.checksums, downloadURL)
		}
		delete(modules, key)
		trafficextensionLog.Debugf("successfully removed stale %s module %v", kind, entry.modulePath)
	}
}

// Expired returns true if the module has not been touched for ModuleExpiry.
func (ce *cacheEntry) expired(expiry time.Duration) bool {
	now := time.Now()
	return now.Sub(ce.last) > expiry
}

var wasmMagicNumber = []byte{0x00, 0x61, 0x73, 0x6d}

func isValidWasmBinary(in []byte) bool {
	// Wasm file header is 8 bytes (magic number + version).
	return len(in) >= 8 && bytes.Equal(in[:4], wasmMagicNumber)
}

// isValidModule checks b against the binary format of the extension type.
func isValidModule(dynamic bool, b []byte) bool {
	if dynamic {
		return isValidDynamicModule(b)
	}
	return isValidWasmBinary(b)
}

// maxBinarySize returns the configured size limit for the extension type.
func maxBinarySize(dynamic bool) int64 {
	if dynamic {
		return features.MaxDynamicModuleBinarySizeBytes
	}
	return features.MaxWasmBinarySizeBytes
}

// moduleKind names the extension type in logs and errors.
func moduleKind(dynamic bool) string {
	if dynamic {
		return "DynamicModule"
	}
	return "Wasm"
}

func moduleSuffix(dynamic bool) string {
	if dynamic {
		return ".so"
	}
	return ".wasm"
}

func (key cacheKey) checksumURL() string {
	if key.dynamicModule {
		return key.downloadURL + "#istio-dynamic-module"
	}
	return key.downloadURL
}

// dynamicModuleMachines maps runtime.GOARCH to the ELF machine type a dynamic module must match.
var dynamicModuleMachines = map[string]elf.Machine{
	"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64, "arm": elf.EM_ARM,
	"ppc64le": elf.EM_PPC64, "s390x": elf.EM_S390, "riscv64": elf.EM_RISCV,
}

// Check the fixed ELF header only. Parsing ELF sections can decompress metadata
// unrelated to platform validation.
func isValidDynamicModule(b []byte) bool {
	machine, ok := dynamicModuleMachines[runtime.GOARCH]
	class := elf.ELFCLASS64
	headerSize := binary.Size(elf.Header64{})
	if runtime.GOARCH == "arm" {
		class = elf.ELFCLASS32
		headerSize = binary.Size(elf.Header32{})
	}
	data := elf.ELFDATA2LSB
	if runtime.GOARCH == "s390x" {
		data = elf.ELFDATA2MSB
	}
	if !ok || len(b) < headerSize || string(b[:len(elf.ELFMAG)]) != elf.ELFMAG {
		return false
	}
	if elf.Class(b[elf.EI_CLASS]) != class || elf.Data(b[elf.EI_DATA]) != data || elf.Version(b[elf.EI_VERSION]) != elf.EV_CURRENT {
		return false
	}
	// Both ELF classes place e_type, e_machine and e_version immediately after e_ident.
	fields := b[elf.EI_NIDENT:]
	return elf.Type(binary.NativeEndian.Uint16(fields)) == elf.ET_DYN &&
		elf.Machine(binary.NativeEndian.Uint16(fields[2:])) == machine &&
		binary.NativeEndian.Uint32(fields[4:]) == uint32(elf.EV_CURRENT)
}

// recordCacheEntriesByType records separate counts for each extension type. The caller holds c.mux.
func (c *LocalFileCache) recordCacheEntriesByType() {
	recordCacheEntries(wasmExtensionType, float64(len(c.wasmModules)))
	recordCacheEntries(dynamicModuleExtensionType, float64(len(c.dynamicModules)))
}
