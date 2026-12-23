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

package compression

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"istio.io/istio/pkg/slices"
	echoclient "istio.io/istio/pkg/test/echo"
	"istio.io/istio/pkg/test/echo/proto"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/util/retry"
)

// Run verifies actual encoded payloads through a configured inbound surface.
// attachment is the selector or targetRefs block, indented beneath spec.
func Run(t framework.TestContext, source echo.Instance, destination, namespace, attachment string) {
	payload := strings.Repeat("Istio response compression.\n", 128)
	var encoded bytes.Buffer
	writer := gzip.NewWriter(&encoded)
	if _, err := writer.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name               string
		codecs             string
		accept             string
		options            string
		etag               string
		contentType        string
		body               string
		wantEncoding       Encoding
		wantETag           string
		unchanged          bool
		echoHeaders        bool
		wantAcceptEncoding string
	}{
		{name: "gzip", codecs: "[{gzip: {}}]", accept: "gzip", wantEncoding: Gzip},
		{name: "brotli", codecs: "[{brotli: {}}]", accept: "br", wantEncoding: Brotli},
		{name: "zstd", codecs: "[{zstd: {}}]", accept: "zstd", wantEncoding: Zstd},
		{name: "wildcard list order", codecs: "[{zstd: {}}, {gzip: {}}, {brotli: {}}]", accept: "*", wantEncoding: Zstd},
		{name: "client quality", codecs: "[{zstd: {}}, {gzip: {}}, {brotli: {}}]", accept: "zstd;q=0.5, gzip;q=1", wantEncoding: Gzip},
		{name: "client order on equal quality", codecs: "[{zstd: {}}, {gzip: {}}]", accept: "gzip, zstd", wantEncoding: Gzip},
		{name: "no matching encoding", codecs: "[{gzip: {}}]", accept: "br"},
		{name: "zero quality", codecs: "[{gzip: {}}]", accept: "gzip;q=0"},
		{name: "no accept encoding", codecs: "[{gzip: {}}]"},
		{name: "disabled empty list", codecs: "[]", accept: "gzip"},
		{name: "below minimum", codecs: "[{gzip: {}}]", accept: "gzip", body: strings.Repeat("a", 499)},
		{name: "custom minimum", codecs: "[{gzip: {}, minContentLength: 10000}]", accept: "gzip"},
		{name: "ineligible content type", codecs: "[{gzip: {}}]", accept: "gzip", contentType: "application/octet-stream"},
		{
			name: "custom content type", codecs: "[{gzip: {}, contentType: [application/x-istio-test]}]", accept: "gzip",
			contentType:  "application/x-istio-test",
			wantEncoding: Gzip,
		},
		{name: "strong etag removed", codecs: "[{gzip: {}}]", accept: "gzip", etag: `"version"`, wantEncoding: Gzip},
		{name: "weak etag retained", codecs: "[{gzip: {}}]", accept: "gzip", etag: `W/"version"`, wantEncoding: Gzip, wantETag: `W/"version"`},
		{name: "strong etag disables", codecs: "[{gzip: {}}]", accept: "gzip", etag: `"version"`, options: "        disableOnEtag: true\n", wantETag: `"version"`},
		{name: "weak etag disables", codecs: "[{gzip: {}}]", accept: "gzip", etag: `W/"version"`, options: "        disableOnEtag: true\n", wantETag: `W/"version"`},
		{
			name:   "accept encoding removed by default",
			codecs: "[{zstd: {}}, {gzip: {}}, {brotli: {}}]",
			accept: "gzip, zstd, br", wantEncoding: Gzip, echoHeaders: true,
		},
		{
			name:   "accept encoding preserved",
			codecs: "[{zstd: {}}, {gzip: {}}, {brotli: {}}]",
			accept: "gzip, zstd, br", wantEncoding: Gzip, echoHeaders: true,
			options: "        removeAcceptEncodingHeader: false\n", wantAcceptEncoding: "gzip, zstd, br",
		},
		{name: "already encoded", codecs: "[{zstd: {}}, {gzip: {}}]", accept: "zstd, gzip", body: encoded.String(), wantEncoding: Gzip, unchanged: true},
		{
			name:   "already encoded with accept encoding preserved",
			codecs: "[{zstd: {}}, {gzip: {}}, {brotli: {}}]", accept: "zstd, gzip, br",
			body: encoded.String(), wantEncoding: Gzip, unchanged: true,
			options: "        removeAcceptEncodingHeader: false\n",
		},
	} {
		t.NewSubTest(tc.name).Run(func(t framework.TestContext) {
			cfg := fmt.Sprintf(`apiVersion: networking.istio.io/v1alpha1
kind: InboundTrafficPolicy
metadata:
  name: response-compression-test
spec:
%s
  http:
    compression:
      response:
        compressors: %s
%s`, attachment, tc.codecs, tc.options)
			t.ConfigIstio().YAML(namespace, cfg).ApplyOrFail(t)
			body := tc.body
			if body == "" {
				body = payload
			}
			contentType := tc.contentType
			if contentType == "" {
				contentType = "text/plain"
			}
			responseHeaders := "Content-Type:" + contentType + ",Content-Length:" + strconv.Itoa(len(body))
			if tc.etag != "" {
				responseHeaders += ",ETag:" + tc.etag
			}
			if tc.unchanged {
				responseHeaders += ",Content-Encoding:gzip"
			}
			query := url.Values{"responseBody": {body}, "headers": {responseHeaders}}
			requestHeaders := http.Header{"Accept-Encoding": {tc.accept}}
			padding := strings.Repeat("x", 1024)
			if tc.echoHeaders {
				// Use the normal echo transcript to observe headers at the application.
				// Padding keeps the response above the default compression threshold.
				query.Del("responseBody")
				query.Set("headers", "Content-Type:text/plain")
				requestHeaders.Set("X-Compression-Test-Padding", padding)
			}
			target := destination + "/?" + query.Encode()
			retry.UntilSuccessOrFail(t, func() error {
				response, wire, err := Call(source, target, requestHeaders)
				if err != nil {
					return err
				}
				if response.StatusCode != http.StatusOK {
					return fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
				}
				if got := response.Header.Get("Content-Encoding"); got != string(tc.wantEncoding) {
					return fmt.Errorf("Content-Encoding=%q, want %q", got, tc.wantEncoding)
				}
				if got := response.Header.Get("ETag"); got != tc.wantETag {
					return fmt.Errorf("ETag=%q, want %q", got, tc.wantETag)
				}
				if tc.unchanged && !bytes.Equal(wire, encoded.Bytes()) {
					return fmt.Errorf("already encoded response was changed")
				}
				decoded, err := Decode(tc.wantEncoding, wire)
				if err != nil {
					return err
				}
				want := body
				if tc.unchanged {
					want = payload
				}
				if tc.echoHeaders {
					application := echoclient.ParseResponses(&proto.ForwardEchoRequest{}, &proto.ForwardEchoResponse{
						Output: []string{string(decoded)},
					})[0]
					if application.RequestHeaders.Get("X-Compression-Test-Padding") != padding {
						return fmt.Errorf("decoded response is missing the application echo transcript")
					}
					seen := application.RequestHeaders.Values("Accept-Encoding")
					if tc.wantAcceptEncoding == "" {
						if len(seen) != 0 {
							return fmt.Errorf("application received Accept-Encoding: %v", seen)
						}
					} else if len(seen) != 1 || seen[0] != tc.wantAcceptEncoding {
						return fmt.Errorf("application Accept-Encoding=%v, want %q", seen, tc.wantAcceptEncoding)
					}
				} else if !bytes.Equal(decoded, []byte(want)) {
					return fmt.Errorf("decoded payload does not match original")
				}
				if tc.wantEncoding != Identity && !tc.unchanged && !strings.Contains(strings.ToLower(response.Header.Get("Vary")), "accept-encoding") {
					return fmt.Errorf("missing Vary: Accept-Encoding")
				}
				return nil
			})
		})
	}
}

// DefaultPolicy configures an untargeted response compression policy.
func DefaultPolicy(name string, encoding Encoding) string {
	codec := string(encoding)
	if encoding == Brotli {
		codec = "brotli"
	}
	return fmt.Sprintf(`apiVersion: networking.istio.io/v1alpha1
kind: InboundTrafficPolicy
metadata:
  name: %s
spec:
  http:
    compression:
      response:
        compressors: [{%s: {}}]
`, name, codec)
}

// CheckDefault verifies the winning policy using its encoding and decoded payload.
// Required response headers can also prove that traffic traversed a waypoint.
func CheckDefault(t framework.TestContext, source echo.Instance, destination string, want Encoding, requiredHeaders http.Header) {
	t.Helper()
	payload := strings.Repeat("Istio compression defaults.\n", 128)
	query := url.Values{"responseBody": {payload}, "headers": {"Content-Type:text/plain,Content-Length:" + strconv.Itoa(len(payload))}}
	retry.UntilSuccessOrFail(t, func() error {
		response, body, err := Call(source, destination+"/?"+query.Encode(), http.Header{"Accept-Encoding": {"zstd, gzip, br"}})
		if err != nil {
			return err
		}
		if got := response.Header.Get("Content-Encoding"); got != string(want) {
			return fmt.Errorf("Content-Encoding = %q, want %q", got, want)
		}
		for name, values := range requiredHeaders {
			if got := response.Header.Values(name); !slices.Equal(got, values) {
				return fmt.Errorf("response header %s = %v, want %v", name, got, values)
			}
		}
		decoded, err := Decode(want, body)
		if err != nil {
			return err
		}
		if string(decoded) != payload {
			return fmt.Errorf("decoded response differs from original payload")
		}
		return nil
	}, retry.Converge(3), retry.Timeout(2*time.Minute))
}
