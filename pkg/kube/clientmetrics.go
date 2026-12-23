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
	"net/url"
	"time"

	clientmetrics "k8s.io/client-go/tools/metrics"

	"istio.io/istio/pkg/monitoring"
)

// The URL path is not a label, to bound cardinality.
var (
	verbLabel = monitoring.CreateLabel("verb")
	codeLabel = monitoring.CreateLabel("code")

	durationBuckets = []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1, 2, 4, 8, 15, 30, 60}

	requestDuration = monitoring.NewDistribution(
		"kube_client_request_duration_seconds",
		"Kubernetes API request latency, including client-side rate limiter wait and retries, by verb and API server host.",
		durationBuckets,
	)

	rateLimiterDuration = monitoring.NewDistribution(
		"kube_client_rate_limiter_duration_seconds",
		"Time Kubernetes API requests waited on the client-side rate limiter, by verb and API server host.",
		durationBuckets,
	)

	requestResults = monitoring.NewSum(
		"kube_client_requests_total",
		"Number of Kubernetes API requests, by status code, verb and API server host.",
	)

	requestRetries = monitoring.NewSum(
		"kube_client_request_retries_total",
		"Number of Kubernetes API request retries, by status code, verb and API server host.",
	)
)

// RegisterClientMetrics makes client-go record request metrics for all Kubernetes clients.
func RegisterClientMetrics() {
	clientmetrics.Register(clientmetrics.RegisterOpts{
		RequestLatency:     latencyAdapter{requestDuration},
		RateLimiterLatency: latencyAdapter{rateLimiterDuration},
		RequestResult:      resultAdapter{},
		RequestRetry:       retryAdapter{},
	})
}

type latencyAdapter struct {
	metric monitoring.Metric
}

func (a latencyAdapter) Observe(_ context.Context, verb string, u url.URL, latency time.Duration) {
	a.metric.With(verbLabel.Value(verb), hostLabel.Value(u.Host)).Record(latency.Seconds())
}

type resultAdapter struct{}

func (resultAdapter) Increment(_ context.Context, code, method, host string) {
	requestResults.With(codeLabel.Value(code), verbLabel.Value(method), hostLabel.Value(host)).Increment()
}

type retryAdapter struct{}

func (retryAdapter) IncrementRetry(_ context.Context, code, method, host string) {
	requestRetries.With(codeLabel.Value(code), verbLabel.Value(method), hostLabel.Value(host)).Increment()
}
