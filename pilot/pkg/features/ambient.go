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

package features

import (
	"fmt"

	wrappers "google.golang.org/protobuf/types/known/wrapperspb"

	"istio.io/istio/pkg/env"
	"istio.io/istio/pkg/log"
)

var (
	EnableAmbient = env.Register(
		"PILOT_ENABLE_AMBIENT",
		false,
		"If enabled, ambient mode can be used. Individual flags configure fine grained enablement; this must be enabled for any ambient functionality.").Get()

	EnableAmbientWaypoints = registerAmbient("PILOT_ENABLE_AMBIENT_WAYPOINTS",
		true, false,
		"If enabled, controllers required for ambient will run. This is required to run ambient mesh.")

	EnableHBONESend = registerAmbient(
		"PILOT_ENABLE_SENDING_HBONE",
		true, false,
		"If enabled, HBONE will be allowed when sending to destinations.")

	EnableSidecarHBONEListening = registerAmbient(
		"PILOT_ENABLE_SIDECAR_LISTENING_HBONE",
		true, false,
		"If enabled, HBONE support can be configured for proxies.")

	EnableAmbientStatus = registerAmbient(
		"AMBIENT_ENABLE_STATUS",
		true, false,
		"If enabled, status messages for ambient mode will be written to resources. "+
			"Currently, this does not do leader election, so may be unsafe to enable with multiple replicas.")

	// Not required for ambient, so disabled by default
	PreferHBONESend = registerAmbient(
		"PILOT_PREFER_SENDING_HBONE",
		false, false,
		"If enabled, HBONE will be preferred when sending to destinations. ")

	// See https://github.com/istio/istio/issues/54921.
	EnableHeadlessHBONESend = registerAmbient(
		"PILOT_ENABLE_HEADLESS_HBONE_SEND",
		false, false,
		"If enabled, sidecars send HBONE to the pods of a headless Kubernetes Service on TCP ports when the Service "+
			"has the annotation networking.istio.io/headless-transport: hbone. Every pod must accept HBONE. "+
			"This is for a sidecar to ambient migration of a StatefulSet.")

	DefaultAllowFromWaypoint = registerAmbient(
		"PILOT_AUTO_ALLOW_WAYPOINT_POLICY",
		false, false,
		"If enabled, zTunnel will receive synthetic authorization policies for each workload ALLOW the Waypoint's identity. "+
			"Unless other ALLOW policies are created, this effectively denies traffic that doesn't go through the waypoint.")

	EnableIngressWaypointRouting = registerAmbient("ENABLE_INGRESS_WAYPOINT_ROUTING", true, false,
		"If true, Gateways will call service waypoints if the 'istio.io/ingress-use-waypoint' label set on the Service.")

	EnableAmbientMultiNetwork = registerAmbient("AMBIENT_ENABLE_MULTI_NETWORK", false, false,
		"If true, the multi-network functionality will be enabled.")

	EnableAmbientBaggage = registerAmbient("AMBIENT_ENABLE_BAGGAGE", false, false,
		"If true, enables waypoints to use baggage header to discover and propagate peer metadata for metrics.")

	EnableAmbientTLSProxyHTTPMetrics = registerAmbient("AMBIENT_ENABLE_TLS_PROXY_HTTP_METRICS", false, false,
		"If true, enables waypoints to register HTTP metrics for cross-cluster requests when using protocols "+
			"like TLS or PROXY.")

	// Using just EnableAmbientMultiNetwork is not enough for users that already experiment with ambient multi-network and use istio from head.
	// While we don't provide much guarantees for alpha features like ambient multi-network, if it's easy to avoid breaking users unnecessarily
	// we should do that.
	//
	// NOTE: This flag does nothing when AMBIENT_ENABLE_MULTI_NETWORK is false.
	EnableAmbientWaypointMultiNetwork = registerAmbient("AMBIENT_ENABLE_MULTI_NETWORK_WAYPOINT", true, false,
		"If true and AMBIENT_ENABLE_MULTI_NETWORK is also true, it will enable waypoints to route requests to clusters on remote networks.")

	EnableAmbientIngressMultiNetwork = registerAmbient("AMBIENT_ENABLE_MULTI_NETWORK_INGRESS", false, false,
		"If true and AMBIENT_ENABLE_MULTI_NETWORK is also true, it will enable ingress gateways to route requests to clusters on remote "+
			"networks while by default ingress gateways will keep traffic local.")

	WaypointLayeredAuthorizationPolicies = env.Register(
		"ENABLE_LAYERED_WAYPOINT_AUTHORIZATION_POLICIES",
		false,
		"If enabled, selector based authorization policies will be enforced as L4 policies in front of the waypoint.").Get()

	// Registered unconditionally (not via registerAmbient) so the default applies in environments
	// where ambient is enabled at runtime rather than via PILOT_ENABLE_AMBIENT; without ambient no
	// Address updates are produced, so this has no effect.
	ScopedAddressPushes = env.Register("AMBIENT_SCOPED_ADDRESS_PUSHES", true,
		"If enabled, ambient Address updates only trigger pushes for waypoints whose attached services or workloads changed, "+
			"and are skipped entirely for sidecar and gateway proxies. If disabled, every Address update triggers a "+
			"full LDS/CDS/EDS push to all waypoints and an RDS push to all proxies.").Get()

	FilterWaypointConfig = env.Register("PILOT_FILTER_WAYPOINT_CONFIG", true,
		"If enabled, a waypoint's config scope holds only its attached services and the services they reference, "+
			"and updates for other services are not pushed to it. If disabled, a waypoint sees every service visible "+
			"to its namespace and receives every update.").Get()

	EnableWdsDryRunAuthzPol = registerAmbient("AMBIENT_ENABLE_DRY_RUN_AUTHORIZATION_POLICY", false, false,
		"If enabled, ztunnel will be configured with dry-run authorizationPolicies. "+
			"Ensure ztunnel is 1.29 or above before enabling this feature. "+
			"Older ztunnel will accept dry-run policies, but enforce them instead of only logging.")

	EnableLegacyIstioMtlsTunnel = registerAmbient("AMBIENT_ENABLE_LEGACY_ISTIO_MTLS_TUNNEL", false, false,
		"If enabled, workloads labeled with security.istio.io/tlsMode=istio that do not support HBONE are marked "+
			"with the LEGACY_ISTIO_MTLS tunnel protocol in WDS. ztunnel logs a warning when it falls back to "+
			"plaintext for such workloads, and waypoints originate Istio mTLS to them on the final hop. "+
			"Keep this disabled until every ztunnel in the mesh can parse the LEGACY_ISTIO_MTLS tunnel protocol; "+
			"older ztunnels cannot and treat the destination as unknown (passthrough plaintext).")

	HBONEInitialStreamWindowSize = func() *wrappers.UInt32Value {
		v := registerAmbient(
			"PILOT_HBONE_INITIAL_STREAM_WINDOW_SIZE",
			uint32(0), uint32(0),
			"Sets the HTTP/2 initial_stream_window_size on HBONE CONNECT upstream clusters generated for "+
				"waypoints and east-west gateways. If 0 (the default), the field is left unset so Envoy's "+
				"built-in default applies.")
		if v == 0 {
			return nil
		}
		return &wrappers.UInt32Value{Value: v}
	}()

	HBONEInitialConnectionWindowSize = func() *wrappers.UInt32Value {
		v := registerAmbient(
			"PILOT_HBONE_INITIAL_CONNECTION_WINDOW_SIZE",
			uint32(0), uint32(0),
			"Sets the HTTP/2 initial_connection_window_size on HBONE CONNECT upstream clusters generated for "+
				"waypoints and east-west gateways. If 0 (the default), the field is left unset so Envoy's "+
				"built-in default applies.")
		if v == 0 {
			return nil
		}
		return &wrappers.UInt32Value{Value: v}
	}()
)

// registerAmbient registers a variable that is allowed only if EnableAmbient is set
func registerAmbient[T env.Parseable](name string, defaultWithAmbient, defaultWithoutAmbient T, description string) T {
	description = ambientDescription(defaultWithAmbient, defaultWithoutAmbient, description)
	if EnableAmbient {
		return env.Register(name, defaultWithAmbient, description).Get()
	}

	_, f := env.Register(name, defaultWithoutAmbient, description).Lookup()
	if f {
		log.Warnf("ignoring %v; requires PILOT_ENABLE_AMBIENT=true", name)
	}
	return defaultWithoutAmbient
}

// ambientDescription notes the ambient default in a variable's description when it differs from the
// default without ambient. Generated references (such as the pilot-discovery environment variable
// docs) are built without PILOT_ENABLE_AMBIENT, so they would otherwise only show the non-ambient default.
func ambientDescription[T env.Parseable](defaultWithAmbient, defaultWithoutAmbient T, description string) string {
	withAmbient := fmt.Sprint(defaultWithAmbient)
	if withAmbient == fmt.Sprint(defaultWithoutAmbient) {
		return description
	}
	return fmt.Sprintf("%s Defaults to %s when PILOT_ENABLE_AMBIENT=true.", description, withAmbient)
}
