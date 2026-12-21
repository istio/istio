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

// Package compression provides binary-safe traffic assertions for compression tests.
package compression

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"istio.io/istio/pkg/test/echo/common/scheme"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
)

type Encoding string

const (
	Identity Encoding = ""
	Gzip     Encoding = "gzip"
	Brotli   Encoding = "br"
	Zstd     Encoding = "zstd"
)

// Call uses the echo forwarder to preserve the encoded response body.
func Call(source echo.Instance, target string, headers http.Header) (*http.Response, []byte, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, nil, fmt.Errorf("invalid HTTP target %q", target)
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil {
			return nil, nil, err
		}
	}
	result, err := source.Call(echo.CallOptions{
		Address: u.Hostname(), Scheme: scheme.Instance(u.Scheme),
		Port: echo.Port{ServicePort: port}, Count: 1, Timeout: 15 * time.Second,
		HTTP:  echo.HTTP{Path: u.RequestURI(), Headers: headers, ResponseBodyBase64: true, DisableCompression: true},
		Retry: echo.Retry{NoRetry: true}, Check: check.OK(),
	})
	if err != nil {
		return nil, nil, err
	}
	response := result.Responses[0]
	encoded, found := response.RawBody["base64"]
	if !found {
		return nil, nil, fmt.Errorf("echo response is missing the base64 body")
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, nil, err
	}
	status, err := strconv.Atoi(response.Code)
	if err != nil {
		return nil, nil, err
	}
	return &http.Response{StatusCode: status, Header: response.ResponseHeaders}, body, nil
}

// Decode independently verifies that the bytes use the advertised codec.
func Decode(encoding Encoding, body []byte) ([]byte, error) {
	switch encoding {
	case Identity:
		return body, nil
	case Gzip:
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		decoded, err := io.ReadAll(reader)
		return decoded, errors.Join(err, reader.Close())
	case Brotli:
		return io.ReadAll(brotli.NewReader(bytes.NewReader(body)))
	case Zstd:
		reader, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return io.ReadAll(reader)
	default:
		return nil, fmt.Errorf("unexpected content encoding %q", encoding)
	}
}
