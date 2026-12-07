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
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"istio.io/istio/pilot/pkg/features"
	pkgtest "istio.io/istio/pkg/test"
)

// stubTransport returns a fixed response body and status for any request, with no network.
type stubTransport struct {
	body          []byte
	code          int
	contentLength int64 // -1 simulates an unknown-length / chunked response
}

func (s stubTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    s.code,
		Body:          io.NopCloser(bytes.NewReader(s.body)),
		Header:        make(http.Header),
		ContentLength: s.contentLength,
	}, nil
}

// getRemoteContentWithRetry must bound how much of a JWKS/OpenID response it reads.
func TestGetRemoteContentResponseSizeLimit(t *testing.T) {
	const limit = int64(1024) // small limit keeps the test fast
	pkgtest.SetForTest(t, &features.JwksResolverMaxResponseBytes, limit)

	valid := []byte(`{"keys":[]}`)
	oversized := []byte(`{"keys":[],"padding":"` + strings.Repeat("A", int(limit)*4) + `"}`)

	cases := []struct {
		name          string
		body          []byte
		code          int
		contentLength int64
		wantErr       string // substring; empty means success
		wantBody      []byte
	}{
		{
			name:     "valid small 200 is accepted in full",
			body:     valid,
			code:     200,
			wantBody: valid,
		},
		{
			name:    "oversized 200 is rejected",
			body:    oversized,
			code:    200,
			wantErr: "exceeds the maximum allowed size",
		},
		{
			name:    "oversized 503 is rejected after a bounded read",
			body:    oversized,
			code:    503,
			wantErr: "status 503",
		},
		{
			name:          "oversized 200 with unknown content length is still bounded",
			body:          oversized,
			code:          200,
			contentLength: -1,
			wantErr:       "exceeds the maximum allowed size",
		},
		{
			name:     "body exactly at the limit is accepted",
			body:     bytes.Repeat([]byte("A"), int(limit)),
			code:     200,
			wantBody: bytes.Repeat([]byte("A"), int(limit)),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &JwksResolver{
				httpClient: &http.Client{Transport: stubTransport{body: c.body, code: c.code, contentLength: c.contentLength}},
			}
			got, err := r.getRemoteContentWithRetry("http://jwks.example.invalid/keys", 0, 5*time.Second)

			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("expected error containing %q, got %v", c.wantErr, err)
				}
				// Even on rejection, never buffer more than the bound (+1 sentinel byte).
				if int64(len(got)) > features.JwksResolverMaxResponseBytes+1 {
					t.Fatalf("read %d bytes, exceeds bound %d", len(got), features.JwksResolverMaxResponseBytes)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(got, c.wantBody) {
				t.Fatalf("expected body of %d bytes, got %d", len(c.wantBody), len(got))
			}
		})
	}
}

// countingReader serves up to `remaining` bytes and records how many were actually read.
type countingReader struct {
	remaining int64
	read      int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > c.remaining {
		n = c.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'A'
	}
	c.remaining -= n
	c.read += n
	return int(n), nil
}

type readerTransport struct{ body io.Reader }

func (t readerTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    200,
		Body:          io.NopCloser(t.body),
		Header:        make(http.Header),
		ContentLength: -1,
	}, nil
}

// TestGetRemoteContentStopsReadingAtLimit asserts the resolver stops consuming bytes at the limit,
// not merely that it rejects an oversized result. Without io.LimitReader the read drains the whole
// source before the size check, reintroducing the memory-exhaustion regression (istio-private/pswg#66);
// this test fails in that case because far more than the limit would be read from the source.
func TestGetRemoteContentStopsReadingAtLimit(t *testing.T) {
	const limit = int64(1024)
	pkgtest.SetForTest(t, &features.JwksResolverMaxResponseBytes, limit)

	// A source far larger than the limit; if the bound were removed, ReadAll would drain all of it.
	src := &countingReader{remaining: limit * 1000}
	r := &JwksResolver{httpClient: &http.Client{Transport: readerTransport{src}}}

	_, err := r.getRemoteContentWithRetry("http://jwks.example.invalid/keys", 0, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "exceeds the maximum allowed size") {
		t.Fatalf("expected oversized rejection, got %v", err)
	}
	if src.read > limit+1 {
		t.Fatalf("read %d bytes from the source; expected <= %d (io.LimitReader is not bounding the read)",
			src.read, limit+1)
	}
}
