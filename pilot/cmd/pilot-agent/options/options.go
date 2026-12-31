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

package options

import (
	"fmt"
	"path/filepath"
	"time"

	"istio.io/istio/pilot/cmd/pilot-agent/status"
	"istio.io/istio/pkg/config/constants"
	dnsClient "istio.io/istio/pkg/dns/client"
	"istio.io/istio/pkg/env"
	"istio.io/istio/pkg/jwt"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/trafficextension"
)

var (
	InstanceIPVar        = env.Register("INSTANCE_IP", "", "")
	PodNameVar           = env.Register("POD_NAME", "", "")
	PodNamespaceVar      = env.Register("POD_NAMESPACE", "", "")
	kubeAppProberNameVar = env.Register(status.KubeAppProberEnvName, "", "")
	ProxyConfigEnv       = env.Register(
		"PROXY_CONFIG",
		"",
		"The proxy configuration. This will be set by the injection - gateways will use file mounts.",
	).Get()

	serviceAccountVar = env.Register("SERVICE_ACCOUNT", "", "Name of service account")
	clusterIDVar      = env.Register("ISTIO_META_CLUSTER_ID", "", "")
	// Provider for XDS auth, e.g., gcp. By default, it is empty, meaning no auth provider.
	xdsAuthProvider = env.Register("XDS_AUTH_PROVIDER", "", "Provider for XDS auth")

	jwtPolicy = env.Register("JWT_POLICY", jwt.PolicyThirdParty,
		"The JWT validation policy.")
	// ProvCert is the environment controlling the use of pre-provisioned certs, for VMs.
	// May also be used in K8S to use a Secret to bootstrap (as a 'refresh key'), but use short-lived tokens
	// with extra SAN (labels, etc) in data path.
	provCert = env.Register("PROV_CERT", "",
		"Set to a directory containing provisioned certs, for VMs").Get()

	// set to "SYSTEM" for ACME/public signed XDS servers.
	xdsRootCA = env.Register("XDS_ROOT_CA", "",
		"Explicitly set the root CA to expect for the XDS connection.").Get()

	workloadIdentitySocketFile = env.Register("WORKLOAD_IDENTITY_SOCKET_FILE", security.DefaultWorkloadIdentitySocketFile,
		fmt.Sprintf("SPIRE workload identity SDS socket filename. If set, an SDS socket with this name must exist at %s", security.WorkloadIdentityPath)).Get()

	workloadIdentitySocketTimeout = env.Register("WORKLOAD_IDENTITY_SOCKET_TIMEOUT", security.DefaultWorkloadIdentitySocketTimeout,
		fmt.Sprintf("How long to wait at startup for the workload identity SDS socket at %s to appear and become healthy. "+
			"This is useful when an external SDS provider, such as SPIRE, may bind its socket after the agent starts. "+
			"If zero (the default), the socket is checked once and the agent does not wait.", security.WorkloadIdentityPath)).Get()

	// set to "SYSTEM" for ACME/public signed CA servers.
	caRootCA = env.Register("CA_ROOT_CA", "",
		"Explicitly set the root CA to expect for the CA connection.").Get()

	outputKeyCertToDir = env.Register("OUTPUT_CERTS", "",
		"The output directory for the key and certificate. If empty, key and certificate will not be saved. "+
			"Must be set for VMs using provisioning certificates.").Get()

	caProviderEnv = env.Register("CA_PROVIDER", "Citadel", "name of authentication provider").Get()
	caEndpointEnv = env.Register("CA_ADDR", "", "Address of the spiffe certificate provider. Defaults to discoveryAddress").Get()

	trustDomainEnv = env.Register("TRUST_DOMAIN", "cluster.local",
		"The trust domain for spiffe certificates").Get()

	secretTTLEnv = env.Register("SECRET_TTL", 24*time.Hour,
		"The cert lifetime requested by istio agent").Get()

	fileDebounceDuration = env.Register("FILE_DEBOUNCE_DURATION", 100*time.Millisecond,
		"The duration for which the file read operation is delayed once file update is detected").Get()

	secretRotationGracePeriodRatioEnv = env.Register("SECRET_GRACE_PERIOD_RATIO", 0.5,
		"The grace period ratio for the cert rotation, by default 0.5.").Get()

	secretRotationGracePeriodRatioJitterEnv = env.Register("SECRET_GRACE_PERIOD_RATIO_JITTER", .01,
		"Randomize the grace period ratio up or down by this amount to stagger cert renewals, by default .01 (~15 minutes over 24 hours).").Get()

	workloadRSAKeySizeEnv = env.Register("WORKLOAD_RSA_KEY_SIZE", 2048,
		"Deprecated: Use WORKLOAD_KEY_ALGORITHM instead. "+
			"Specify the RSA key size to use for workload certificates.").Get()
	workloadKeyAlgorithmEnv = env.Register("WORKLOAD_KEY_ALGORITHM", "",
		"The algorithm of the workload private key. One of RSA_2048, RSA_3072, RSA_4096, ECDSA_P256, ECDSA_P384, "+
			"ML_DSA_44, ML_DSA_65, ML_DSA_87. When empty, the key comes from the deprecated ECC_SIGNATURE_ALGORITHM, "+
			"ECC_CURVE and WORKLOAD_RSA_KEY_SIZE (an RSA 2048 key by default).").Get()
	pkcs8KeysEnv = env.Register("PKCS8_KEY", false,
		"Whether to generate PKCS#8 private keys").Get()
	eccSigAlgEnv = env.Register("ECC_SIGNATURE_ALGORITHM", "",
		"Deprecated: Use WORKLOAD_KEY_ALGORITHM instead. "+
			"The type of ECC signature algorithm to use when generating private keys").Get()
	eccCurvEnv = env.Register("ECC_CURVE", "P256",
		"Deprecated: Use WORKLOAD_KEY_ALGORITHM instead. "+
			"The elliptic curve to use when ECC_SIGNATURE_ALGORITHM is set to ECDSA").Get()
	fileMountedCertsEnv = env.Register("FILE_MOUNTED_CERTS", false, "").Get()
	credFetcherTypeEnv  = env.Register("CREDENTIAL_FETCHER_TYPE", security.JWT,
		"The type of the credential fetcher. Currently supported types include GoogleComputeEngine").Get()
	credIdentityProvider = env.Register("CREDENTIAL_IDENTITY_PROVIDER", "GoogleComputeEngine",
		"The identity provider for credential. Currently default supported identity provider is GoogleComputeEngine").Get()
	// EnableSelfDiscovery controls whether pilot-agent adds a local_cluster static cluster to the bootstrap
	// for zone-aware routing support. Set ISTIO_META_ENABLE_SELF_DISCOVERY=true via proxyMetadata.
	EnableSelfDiscovery = env.Register("ISTIO_META_ENABLE_SELF_DISCOVERY", false,
		"If set to true, pilot-agent will configure a local_cluster static cluster in the Envoy bootstrap "+
			"to support zone-aware load balancing.")

	// DNSCaptureByAgent is a copy of the env var in the init code.
	DNSCaptureByAgent = env.Register("ISTIO_META_DNS_CAPTURE", false,
		"If set to true, enable the capture of outgoing DNS packets on port 53, redirecting to istio-agent on :15053")
	DeltaNDS = env.Register("ISTIO_META_DELTA_NDS", false,
		"If set to true, enable incremental Name Discovery Service updates on Delta ADS streams. Agents using the legacy IP "+
			"allocator (PILOT_ENABLE_IP_AUTOALLOCATE=false with ISTIO_META_DNS_AUTO_ALLOCATE) receive full tables")
	// EnableDNSAtGateway enables DNS server at Gateways.
	EnableDNSAtGateway = env.Register("ISTIO_META_ENABLE_DNS_SERVER", false,
		"If set to true, starts the DNS server on :15053. This won't automatically capture the DNS traffic and can be used "+
			"when we want Gateways to resolve DNS using this as Resolver for use cases like Dynamic Forward Proxy")

	// DNSCaptureAddr is the address istio-agent listens on for the DNS proxy.
	DNSCaptureAddr = env.Register("DNS_PROXY_ADDR", constants.DefaultDNSProxyAddr,
		"Custom address for the DNS proxy. If it ends with :53 and running as root allows running without iptable DNS capture")

	DNSForwardParallel = env.Register("DNS_FORWARD_PARALLEL", false,
		"If set to true, agent will send parallel DNS queries to all upstream nameservers")

	DNSForwardTimeout = env.Register("DNS_FORWARD_TIMEOUT", dnsClient.DefaultUpstreamTimeout,
		"Timeout for upstream DNS queries. Defaults to 5 seconds")

	// Ability of istio-agent to retrieve proxyConfig via XDS for dynamic configuration updates
	enableProxyConfigXdsEnv = env.Register("PROXY_CONFIG_XDS_AGENT", false,
		"If set to true, agent retrieves dynamic proxy-config updates via xds channel").Get()

	wasmInsecureRegistries = env.Register("WASM_INSECURE_REGISTRIES", "",
		"Deprecated: Use TRAFFIC_EXTENSION_INSECURE_REGISTRIES instead. "+
			"Allow agent pull wasm plugin from insecure registries or https server, for example: 'localhost:5000,docker-registry:5000'").Get()

	wasmModuleExpiry = env.Register("WASM_MODULE_EXPIRY", trafficextension.DefaultModuleExpiry,
		"Deprecated: Use TRAFFIC_EXTENSION_MODULE_EXPIRY instead. Cache expiration duration for a wasm module.").Get()

	wasmPurgeInterval = env.Register("WASM_PURGE_INTERVAL", trafficextension.DefaultPurgeInterval,
		"Deprecated: Use TRAFFIC_EXTENSION_PURGE_INTERVAL instead. Interval between checking the expiration of wasm modules").Get()

	wasmHTTPRequestTimeout = env.Register("WASM_HTTP_REQUEST_TIMEOUT", trafficextension.DefaultHTTPRequestTimeout,
		"Deprecated: Use TRAFFIC_EXTENSION_HTTP_REQUEST_TIMEOUT instead. Timeout per a HTTP request for pulling a Wasm module via http/https").Get()

	wasmHTTPRequestMaxRetries = env.Register("WASM_HTTP_REQUEST_MAX_RETRIES", trafficextension.DefaultHTTPRequestMaxRetries,
		"Deprecated: Use TRAFFIC_EXTENSION_HTTP_REQUEST_MAX_RETRIES instead. "+
			"Maximum number of HTTP/HTTPS request retries for pulling a Wasm module via http/https").Get()

	trafficExtensionInsecureRegistries = env.Register("TRAFFIC_EXTENSION_INSECURE_REGISTRIES", wasmInsecureRegistries,
		"Insecure registries or HTTPS servers for pulling traffic extension modules. Defaults to WASM_INSECURE_REGISTRIES.").Get()

	trafficExtensionModuleExpiry = env.Register("TRAFFIC_EXTENSION_MODULE_EXPIRY", wasmModuleExpiry,
		"Cache expiration duration for a traffic extension module. Defaults to WASM_MODULE_EXPIRY.").Get()

	trafficExtensionPurgeInterval = env.Register("TRAFFIC_EXTENSION_PURGE_INTERVAL", wasmPurgeInterval,
		"Interval between checking the expiration of traffic extension modules. Defaults to WASM_PURGE_INTERVAL.").Get()

	trafficExtensionHTTPRequestTimeout = env.Register("TRAFFIC_EXTENSION_HTTP_REQUEST_TIMEOUT", wasmHTTPRequestTimeout,
		"Timeout per HTTP/HTTPS request for pulling a traffic extension module. Defaults to WASM_HTTP_REQUEST_TIMEOUT.").Get()

	trafficExtensionHTTPRequestMaxRetries = env.Register("TRAFFIC_EXTENSION_HTTP_REQUEST_MAX_RETRIES", wasmHTTPRequestMaxRetries,
		"Maximum HTTP/HTTPS request retries for pulling a traffic extension module. Defaults to WASM_HTTP_REQUEST_MAX_RETRIES.").Get()

	enableWDSEnv, enableWDSEnvWasSet = env.Register("PEER_METADATA_DISCOVERY", false,
		"If set to true, enable the peer metadata discovery extension in Envoy").Lookup()

	envoyStatusPortEnv = env.Register("ENVOY_STATUS_PORT", 15021,
		"Envoy health status port value").Get()
	envoyPrometheusPortEnv = env.Register("ENVOY_PROMETHEUS_PORT", 15090,
		"Envoy prometheus redirection port value").Get()

	envoySecureMetricsPortEnv = env.Register("ENVOY_SECURE_METRICS_PORT", 0,
		"Envoy mTLS metrics port value (Envoy stats only)").Get()

	envoySecureMergedMetricsPortEnv = env.Register("ENVOY_SECURE_MERGED_METRICS_PORT", 0,
		"Envoy mTLS merged metrics port value (Envoy + app + agent stats)").Get()

	// Defined by https://github.com/grpc/proposal/blob/c5722a35e71f83f07535c6c7c890cf0c58ec90c0/A27-xds-global-load-balancing.md#xdsclient-and-bootstrap-file
	grpcBootstrapEnv = env.Register("GRPC_XDS_BOOTSTRAP", filepath.Join(constants.ConfigPathDir, "grpc-bootstrap.json"),
		"Path where gRPC expects to read a bootstrap file. Agent will generate one if set.").Get()

	disableEnvoyEnv = env.Register("DISABLE_ENVOY", false,
		"Disables all Envoy agent features.").Get()

	// certSigner is cert signer for workload cert
	certSigner = env.Register("ISTIO_META_CERT_SIGNER", "",
		"The cert signer info for workload cert")

	istiodSAN = env.Register("ISTIOD_SAN", "",
		"Override the ServerName used to validate Istiod certificate. "+
			"Can be used as an alternative to setting /etc/hosts for VMs - discovery address will be an IP:port")

	minimumDrainDurationEnv = env.Register("MINIMUM_DRAIN_DURATION",
		5*time.Second,
		"The minimum duration for which agent waits before it checks for active connections and terminates proxy "+
			"when number of active connections become zero").Get()

	exitOnZeroActiveConnectionsEnv = env.Register("EXIT_ON_ZERO_ACTIVE_CONNECTIONS",
		false,
		"When set to true, terminates proxy when number of active connections become zero during draining").Get()

	envoySkipDeprecatedLogsEnv = env.Register("ENVOY_SKIP_DEPRECATED_LOGS",
		true,
		"By default, deprecated log messages are skipped, Set to 'false' to display all deprecated log messages.").Get()
)
