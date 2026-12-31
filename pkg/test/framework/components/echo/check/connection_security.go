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

package check

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"istio.io/api/label"
	"istio.io/istio/pkg/test/echo/common/scheme"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/cluster"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/istio"
	"istio.io/istio/pkg/test/util/retry"
)

// ConnectionSecurityPolicy returns a checker that fails unless the call opened new connections and
// the destination reported all of them with the given connection_security_policy: "mutual_tls", or
// "unknown" for plaintext. It reads the metrics of ztunnel, or of the service waypoint when the call
// goes through one, because ztunnel can't add the header that MTLSForHTTP reads.
//
// It reads the counters when it is built, so build it just before the call. The call must set
// NewConnectionPerRequest, because only a new connection raises the counter. It picks the metric
// from opts.Scheme and opts.To, so set both before you build it.
func ConnectionSecurityPolicy(t framework.TestContext, from echo.Instance, opts echo.CallOptions, policy string) echo.Checker {
	t.Helper()
	m := newSecurityCounter(t, from, opts, policy)
	var before securityCounts
	retry.UntilSuccessOrFail(t, func() (err error) {
		before, err = m.read()
		return err
	})
	return func(result echo.CallResult, err error) error {
		if err != nil {
			return err
		}
		after, err := m.read()
		if err != nil {
			return err
		}
		grew, grewAny := after.policy-before.policy, after.any-before.any
		if grew <= 0 {
			return fmt.Errorf("no new connection with %s: counter was %v, now %v", m, before.policy, after.policy)
		}
		// One connection with another policy must fail the check.
		if grewAny != grew {
			return fmt.Errorf("%v new connections, but only %v with %s", grewAny, grew, m)
		}
		return nil
	}
}

type securityCounter struct {
	opts      echo.CallOptions
	policy    string
	metric    string
	namespace string
	selector  string
	path      string
	labels    map[string]string
}

type securityCounts struct {
	policy float64
	any    float64
}

func newSecurityCounter(t framework.TestContext, from echo.Instance, opts echo.CallOptions, policy string) securityCounter {
	dst := opts.To.Config()
	m := securityCounter{
		opts:      opts,
		policy:    policy,
		metric:    "istio_tcp_connections_opened_total",
		namespace: istio.GetOrFail(t).Settings().ZtunnelNamespace,
		selector:  "app=ztunnel",
		path:      "/metrics",
		// Version labels are left out, so calls that land on any version count.
		labels: map[string]string{
			"reporter":                      "destination",
			"source_canonical_service":      from.ServiceName(),
			"source_workload_namespace":     from.NamespaceName(),
			"destination_service_name":      dst.Service,
			"destination_service_namespace": dst.Namespace.Name(),
		},
	}
	if dst.HasServiceAddressedWaypointProxy() && from.Config().WaypointClient() {
		// The client's HBONE connection ends at the waypoint, so this proves mTLS only from the
		// client to the waypoint.
		m.namespace = dst.Namespace.Name()
		m.selector = label.IoK8sNetworkingGatewayGatewayName.Name + "=" + dst.ServiceWaypointProxy
		m.path = "/stats/prometheus"
		m.labels["reporter"] = "waypoint"
		if opts.Scheme == scheme.HTTP {
			m.metric = "istio_requests_total"
		}
	}
	return m
}

func (m securityCounter) String() string {
	return fmt.Sprintf("connection_security_policy=%q in %s%v", m.policy, m.metric, m.labels)
}

// read sums the counter over all matching pods in every cluster of the destination, because
// each pod reports only the connections it handled.
func (m securityCounter) read() (securityCounts, error) {
	var c securityCounts
	for _, cls := range m.opts.To.Clusters() {
		pods, err := cls.Kube().CoreV1().Pods(m.namespace).List(context.TODO(), metav1.ListOptions{LabelSelector: m.selector})
		if err != nil {
			return c, fmt.Errorf("list pods %q in %s/%s: %v", m.selector, cls.Name(), m.namespace, err)
		}
		running := 0
		for _, pod := range pods.Items {
			// A pod that is not running serves no metrics and handles no new connections.
			if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
				continue
			}
			running++
			got, err := m.readPod(cls, pod.Name)
			if err != nil {
				return c, fmt.Errorf("metrics of %s/%s: %v", m.namespace, pod.Name, err)
			}
			c.policy += got.policy
			c.any += got.any
		}
		if running == 0 {
			return c, fmt.Errorf("no running pods %q in %s/%s", m.selector, cls.Name(), m.namespace)
		}
	}
	return c, nil
}

func (m securityCounter) readPod(cls cluster.Cluster, pod string) (securityCounts, error) {
	// The check reads every pod before and after each call, and the API server proxy is faster
	// than opening a port-forward each time.
	raw, err := cls.Kube().CoreV1().Pods(m.namespace).ProxyGet("http", pod, "15020", m.path, nil).DoRaw(context.TODO())
	if err != nil {
		return securityCounts{}, err
	}
	return m.count(bytes.NewReader(raw))
}

func (m securityCounter) count(in io.Reader) (securityCounts, error) {
	var c securityCounts
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(in)
	if err != nil {
		return c, err
	}
	family, ok := families[m.metric]
	if !ok {
		// No connection matched the metric yet.
		return c, nil
	}
	for _, metric := range family.GetMetric() {
		labels := map[string]string{}
		for _, l := range metric.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if !matches(labels, m.labels) {
			continue
		}
		// ztunnel uses OpenMetrics names, so the parser reads its counters as untyped.
		v := metric.GetCounter().GetValue() + metric.GetUntyped().GetValue()
		c.any += v
		if labels["connection_security_policy"] == m.policy {
			c.policy += v
		}
	}
	return c, nil
}

func matches(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
