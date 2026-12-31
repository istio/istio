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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"istio.io/istio/pilot/pkg/features"
)

func TestWasmHTTPFetch(t *testing.T) {
	var ts *httptest.Server

	cases := []struct {
		name           string
		handler        func(http.ResponseWriter, *http.Request, int)
		timeout        time.Duration
		wantNumRequest int
		wantErrorRegex string
	}{
		{
			name: "download ok",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				fmt.Fprintln(w, "wasm")
			},
			timeout:        5 * time.Second,
			wantNumRequest: 1,
		},
		{
			name: "download retry",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				if num <= 2 {
					w.WriteHeader(http.StatusInternalServerError)
				} else {
					fmt.Fprintln(w, "wasm")
				}
			},
			timeout:        5 * time.Second,
			wantNumRequest: 4,
		},
		{
			name: "download max retry",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			timeout:        5 * time.Second,
			wantNumRequest: 5,
			wantErrorRegex: "module download failed after 5 attempts, last error: module download request failed: status code 500",
		},
		{
			name: "download is never tried by immediate context timeout",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			timeout:        0, // Immediately timeout in the context level.
			wantNumRequest: 0, // Should not retried because it is already timed out.
			wantErrorRegex: "module download failed after 1 attempts, last error: Get \"[^\"]+\": context deadline exceeded",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotNumRequest := 0
			wantWasmModule := "wasm\n"
			ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.handler(w, r, gotNumRequest)
				gotNumRequest++
			}))
			defer ts.Close()
			fetcher := NewHTTPFetcher(DefaultHTTPRequestTimeout, DefaultHTTPRequestMaxRetries)
			fetcher.initialBackoff = time.Microsecond
			ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
			defer cancel()
			b, err := fetcher.Fetch(ctx, ts.URL, false, features.MaxWasmBinarySizeBytes, false)
			if c.wantNumRequest != gotNumRequest {
				t.Errorf("Wasm download request got %v, want %v", gotNumRequest, c.wantNumRequest)
			}
			if c.wantErrorRegex != "" {
				if err == nil {
					t.Errorf("Wasm download got no error, want error regex `%v`", c.wantErrorRegex)
				} else if matched, regexErr := regexp.MatchString(c.wantErrorRegex, err.Error()); regexErr != nil || !matched {
					t.Errorf("Wasm download got error `%v`, want error regex `%v`", err, c.wantErrorRegex)
				}
			} else if string(b) != wantWasmModule {
				t.Errorf("downloaded wasm module got %v, want wasm", string(b))
			}
		})
	}
}

func TestWasmHTTPInsecureServer(t *testing.T) {
	var ts *httptest.Server

	cases := []struct {
		name            string
		handler         func(http.ResponseWriter, *http.Request, int)
		insecure        bool
		wantNumRequest  int
		wantErrorSuffix string
	}{
		{
			name: "download fail",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				fmt.Fprintln(w, "wasm")
			},
			insecure:        false,
			wantErrorSuffix: "x509: certificate signed by unknown authority",
			wantNumRequest:  0,
		},
		{
			name: "download ok",
			handler: func(w http.ResponseWriter, r *http.Request, num int) {
				fmt.Fprintln(w, "wasm")
			},
			insecure:       true,
			wantNumRequest: 1,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotNumRequest := 0
			wantWasmModule := "wasm\n"
			ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.handler(w, r, gotNumRequest)
				gotNumRequest++
			}))
			defer ts.Close()
			fetcher := NewHTTPFetcher(DefaultHTTPRequestTimeout, DefaultHTTPRequestMaxRetries)
			fetcher.initialBackoff = time.Microsecond
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			b, err := fetcher.Fetch(ctx, ts.URL, c.insecure, features.MaxWasmBinarySizeBytes, false)
			if c.wantNumRequest != gotNumRequest {
				t.Errorf("Wasm download request got %v, want %v", gotNumRequest, c.wantNumRequest)
			}
			if c.wantErrorSuffix != "" {
				if err == nil {
					t.Errorf("Wasm download got no error, want error suffix `%v`", c.wantErrorSuffix)
				} else if !strings.HasSuffix(err.Error(), c.wantErrorSuffix) {
					t.Errorf("Wasm download got error `%v`, want error suffix `%v`", err, c.wantErrorSuffix)
				}
			} else if string(b) != wantWasmModule {
				t.Errorf("downloaded wasm module got %v, want wasm", string(b))
			}
		})
	}
}

func createTar(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name: "plugin.wasm",
		Mode: 0o600,
		Size: int64(len(b)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func createGZ(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestHTTPFetchCompressedOrTarFile(t *testing.T) {
	modules := []struct {
		name    string
		binary  []byte
		maxSize int64
		dynamic bool
	}{
		{"wasm", append(wasmMagicNumber, 0x00, 0x00, 0x00, 0x00), features.MaxWasmBinarySizeBytes, false},
	}
	if b := testDynamicModuleBinary(); b != nil {
		modules = append(modules, struct {
			name    string
			binary  []byte
			maxSize int64
			dynamic bool
		}{"dynamic module", b, features.MaxDynamicModuleBinarySizeBytes, true})
	}
	for _, m := range modules {
		tarball := createTar(t, m.binary)
		packed := []struct {
			name string
			body []byte
		}{
			{"plain binary", m.binary},
			{"tarball", tarball},
			{"gzipped binary", createGZ(t, m.binary)},
			{"gzipped tarball", createGZ(t, tarball)},
		}
		for _, c := range packed {
			t.Run(m.name+"/"+c.name, func(t *testing.T) {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Write(c.body)
				}))
				defer ts.Close()
				fetcher := NewHTTPFetcher(DefaultHTTPRequestTimeout, DefaultHTTPRequestMaxRetries)
				fetcher.initialBackoff = time.Microsecond
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				b, err := fetcher.Fetch(ctx, ts.URL, false, m.maxSize, m.dynamic)
				if err != nil {
					t.Errorf("download got an unexpected error: %v", err)
				}
				if diff := cmp.Diff(m.binary, b); diff != "" {
					if len(diff) > 500 {
						diff = diff[:500]
					}
					t.Errorf("unexpected binary: (-want, +got)\n%v", diff)
				}
			})
		}
	}
}

// createTarWithRawSize builds a single-entry tar stream whose size field is written
// verbatim, so tests can declare sizes that tar.Writer refuses to emit.
func createTarWithRawSize(t *testing.T, name string, typeflag byte, size []byte) []byte {
	t.Helper()
	b := make([]byte, 512)
	copy(b[0:100], name)
	copy(b[100:108], "0000644\x00")
	copy(b[124:136], size)
	copy(b[136:148], "00000000000\x00")
	b[156] = typeflag
	copy(b[257:263], "ustar\x00")
	copy(b[263:265], "00")
	for i := 148; i < 156; i++ {
		b[i] = ' '
	}
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	// A tar stream is terminated by two zero blocks.
	return append(b, make([]byte, 1024)...)
}

// negativeSize is the GNU base-256 encoding of -1, which the octal size field cannot express.
func negativeSize() []byte {
	return bytes.Repeat([]byte{0xff}, 12)
}

// oversizeSize is the GNU base-256 encoding of 1<<60, far above the Wasm size limit.
func oversizeSize() []byte {
	b := make([]byte, 12)
	b[0] = 0x80
	b[4] = 0x10
	return b
}

func TestGetFirstFileFromTarRejectsUnreasonableSize(t *testing.T) {
	cases := []struct {
		name     string
		typeflag byte
		size     []byte
		tooLarge bool
	}{
		// A directory is a header-only type, so archive/tar leaves Size unvalidated.
		{"negative", tar.TypeDir, negativeSize(), false},
		{"oversize", tar.TypeReg, oversizeSize(), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := createTarWithRawSize(t, "plugin.wasm", c.typeflag, c.size)
			if !isPosixTar(b) {
				t.Fatal("expected the crafted archive to be detected as a tar")
			}
			got, err := getFirstFileFromTar(b, features.MaxWasmBinarySizeBytes)
			if got != nil {
				t.Errorf("expected nil, got %d bytes", len(got))
			}
			if errors.Is(err, errModuleTooLarge) != c.tooLarge {
				t.Errorf("got error %v, want too large=%v", err, c.tooLarge)
			}
			unboxed, err := unboxIfPossible(b, features.MaxWasmBinarySizeBytes, false)
			if c.tooLarge {
				// An oversized file must fail rather than be truncated.
				if !errors.Is(err, errModuleTooLarge) {
					t.Errorf("expected a too large error, got %v", err)
				}
				return
			}
			// unboxIfPossible must fall back to the original bytes rather than loop.
			if err != nil || !bytes.Equal(unboxed, b) {
				t.Errorf("expected the original bytes back, got %d bytes, err %v", len(unboxed), err)
			}
		})
	}
}

func TestHTTPFetchRejectsOversizedModule(t *testing.T) {
	const maxSize = 1024
	wasmOfSize := func(size int) []byte {
		return append(append([]byte{}, wasmMagicNumber...), make([]byte, size-len(wasmMagicNumber))...)
	}
	cases := []struct {
		name     string
		body     []byte
		want     []byte
		tooLarge bool
	}{
		{name: "binary at limit", body: wasmOfSize(maxSize), want: wasmOfSize(maxSize)},
		{name: "binary over limit", body: wasmOfSize(maxSize + 1), tooLarge: true},
		// Gzip compresses the zero padding below the limit, so only the unpacked size exceeds it.
		{name: "gzipped binary at limit", body: createGZ(t, wasmOfSize(maxSize)), want: wasmOfSize(maxSize)},
		{name: "gzipped binary over limit", body: createGZ(t, wasmOfSize(maxSize+1)), tooLarge: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(c.body)
			}))
			defer ts.Close()
			fetcher := NewHTTPFetcher(DefaultHTTPRequestTimeout, DefaultHTTPRequestMaxRetries)
			fetcher.initialBackoff = time.Microsecond
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			b, err := fetcher.Fetch(ctx, ts.URL, false, maxSize, false)
			if c.tooLarge {
				if !errors.Is(err, errModuleTooLarge) || b != nil {
					t.Fatalf("expected a too large error, got %d bytes, err %v", len(b), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(b, c.want) {
				t.Errorf("got %d bytes, want %d", len(b), len(c.want))
			}
		})
	}
}
