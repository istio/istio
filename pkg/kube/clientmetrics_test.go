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

package kube

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/atomic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"istio.io/istio/pkg/monitoring/monitortest"
)

func TestClientMetrics(t *testing.T) {
	RegisterClientMetrics()
	mt := monitortest.New(t)

	throttled := atomic.NewBool(false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if throttled.CompareAndSwap(false, true) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"default"}}`))
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")

	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: 5, Burst: 1})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := client.CoreV1().Namespaces().Get(context.Background(), "default", metav1.GetOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	mt.Assert("kube_client_requests_total", map[string]string{"code": "429", "verb": "GET", "host": host}, monitortest.Exactly(1))
	mt.Assert("kube_client_requests_total", map[string]string{"code": "200", "verb": "GET", "host": host}, monitortest.Exactly(2))
	mt.Assert("kube_client_request_retries_total", map[string]string{"verb": "GET", "host": host}, monitortest.Exactly(1))
	mt.Assert("kube_client_request_duration_seconds", map[string]string{"verb": "GET", "host": host}, func(v any) error {
		if n := v.(*dto.Histogram).GetSampleCount(); n != 2 {
			return fmt.Errorf("want 2 samples, got %v", n)
		}
		return nil
	})
	mt.Assert("kube_client_rate_limiter_duration_seconds", map[string]string{"verb": "GET", "host": host}, func(v any) error {
		if n := v.(*dto.Histogram).GetSampleCount(); n != 3 {
			return fmt.Errorf("want 3 samples, got %v", n)
		}
		return nil
	})
}
