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
	gotls "crypto/tls"
	"strings"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/model/credentials"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pkg/log"
	pm "istio.io/istio/pkg/model"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/spiffe"
)

const (
	// SDSClusterName is the name of the cluster for SDS connections
	SDSClusterName = pm.SDSClusterName

	// SDSDefaultResourceName is the default name in sdsconfig, used for fetching normal key/cert.
	SDSDefaultResourceName = pm.SDSDefaultResourceName

	// SDSRootResourceName is the sdsconfig name for root CA, used for fetching root cert.
	SDSRootResourceName = pm.SDSRootResourceName

	// ThirdPartyJwtPath is the token volume mount file name for k8s trustworthy jwt token.
	ThirdPartyJwtPath = "/var/run/secrets/tokens/istio-token"

	// SdsCaSuffix is the suffix of the sds resource name for root CA.
	SdsCaSuffix = credentials.SdsCaSuffix

	// EnvoyJwtFilterName is the name of the Envoy JWT filter. This should be the same as the name defined
	// in https://github.com/envoyproxy/envoy/blob/v1.9.1/source/extensions/filters/http/well_known_names.h#L48
	EnvoyJwtFilterName = "envoy.filters.http.jwt_authn"
)

var SDSAdsConfig = &core.ConfigSource{
	ConfigSourceSpecifier: &core.ConfigSource_Ads{
		Ads: &core.AggregatedConfigSource{},
	},
	// We intentionally do *not* set InitialFetchTimeout to 0s here, as this is used for
	// credentialName SDS which may refer to secrets which do not exist. We do not want to block the
	// entire listener/cluster in these cases.
	ResourceApiVersion: core.ApiVersion_V3,
}

// ConstructSdsSecretConfigForCredential constructs SDS secret configuration
// referencing a credential by name, resolved from a DestinationRule or Gateway.
func ConstructSdsSecretConfigForCredential(name string, credentialSocketExist bool, push *model.PushContext) *tls.SdsSecretConfig {
	return constructSdsSecretConfigForCredential(name, credentialSocketExist, push, false)
}

// ConstructSdsSecretConfigForCaCredential constructs SDS secret configuration
// referencing a CA certificate, for a credential name stored in a
// DestinationRule's ClientTLSSettings, either in caCertCredentialName or
// credentialName with the CA cert suffix appended.
//
// It differs for "sds://" names. The "-cacert" suffix is never appended to
// them, because the resource name is sent verbatim to the external SDS server.
// If no external SDS server is reachable we fall back to resolving the name as
// a Kubernetes Secret via istiod, and at that point the suffix is what tells
// istiod to serve the CA rather than the certificate and key, so it has to be
// restored.
func ConstructSdsSecretConfigForCaCredential(name string, credentialSocketExist bool, push *model.PushContext) *tls.SdsSecretConfig {
	return constructSdsSecretConfigForCredential(name, credentialSocketExist, push, true)
}

func constructSdsSecretConfigForCredential(name string, credentialSocketExist bool, push *model.PushContext, isCA bool) *tls.SdsSecretConfig {
	if name == "" {
		return nil
	}
	if name == credentials.BuiltinGatewaySecretTypeURI {
		return ConstructSdsSecretConfig(SDSDefaultResourceName)
	}
	if name == credentials.BuiltinGatewaySecretTypeURI+SdsCaSuffix {
		return ConstructSdsSecretConfig(SDSRootResourceName)
	}
	// External SDS: credentialName format is "sds://<resource-name>".
	// The resource name (after stripping the sds:// prefix) is sent as-is to the SDS server,
	// allowing the server to differentiate between different certificates.
	//
	// Priority order:
	//   1. UDS socket (credential metadata on the proxy) — local SDS agent on the gateway pod
	//   2. SDS extension provider in meshConfig — remote SDS server referenced by service/port
	//   3. ADS fallback — treat resource name as a Kubernetes Secret reference via istiod
	//
	// Currently only a single SDS extension provider is supported; the first one found is used.
	// To support multiple providers in the future, the format could be extended to
	// "sds://<resource-name>@<provider-name>" to allow explicit provider selection.
	if strings.HasPrefix(name, security.SDSExternalCredentialPrefix) {
		resourceName, _ := strings.CutPrefix(name, security.SDSExternalCredentialPrefix)
		if credentialSocketExist {
			// Preserve full name (including sds:// prefix) for backward compatibility —
			// existing UDS-based SDS agents expect the complete credentialName as the resource name.
			return ConstructSdsSecretConfigForCredentialSocket(name, security.SDSExternalClusterName, "")
		}
		if push != nil {
			for _, provider := range push.Mesh.ExtensionProviders {
				if provider.GetSds() != nil {
					hostName, cluster, err := model.LookupCluster(push, provider.GetSds().Service, int(provider.GetSds().Port))
					if err != nil {
						model.IncLookupClusterFailures("externalSds")
						log.Errorf("could not find cluster for external sds provider %q: %v", provider.GetSds(), err)
						return nil
					}
					return ConstructSdsSecretConfigForCredentialSocket(resourceName, cluster, hostName)
				}
			}
		}
		// No UDS socket or extension provider — fall back to ADS (Kubernetes Secret via istiod)
		name = resourceName
		if isCA {
			name = normalizeCaCertCredentialName(name)
		}
	}

	return &tls.SdsSecretConfig{
		Name:      credentials.ToResourceName(name),
		SdsConfig: SDSAdsConfig,
	}
}

// ConstructSdsSecretConfigForCredentialSocket constructs SDS Secret Configuration based on CredentialNameSocketPath
func ConstructSdsSecretConfigForCredentialSocket(name string, clusterName string, hostName string) *tls.SdsSecretConfig {
	return &tls.SdsSecretConfig{
		Name: name,
		SdsConfig: &core.ConfigSource{
			ConfigSourceSpecifier: &core.ConfigSource_ApiConfigSource{
				ApiConfigSource: &core.ApiConfigSource{
					ApiType:                   core.ApiConfigSource_GRPC,
					SetNodeOnFirstMessageOnly: true,
					TransportApiVersion:       core.ApiVersion_V3,
					GrpcServices: []*core.GrpcService{
						{
							TargetSpecifier: &core.GrpcService_EnvoyGrpc_{
								EnvoyGrpc: &core.GrpcService_EnvoyGrpc{
									ClusterName: clusterName,
									Authority:   hostName,
								},
							},
						},
					},
				},
			},
			ResourceApiVersion: core.ApiVersion_V3,
		},
	}
}

// ConstructSdsSecretConfig constructs SDS Secret Configuration for workload proxy.
func ConstructSdsSecretConfig(name string) *tls.SdsSecretConfig {
	return pm.ConstructSdsSecretConfig(name)
}

func AppendURIPrefixToTrustDomain(trustDomainAliases []string) []string {
	res := make([]string, 0, len(trustDomainAliases))
	for _, td := range trustDomainAliases {
		res = append(res, spiffe.URIPrefix+td+"/")
	}
	return res
}

// ApplyToCommonTLSContext completes the commonTlsContext
func ApplyToCommonTLSContext(tlsContext *tls.CommonTlsContext, proxy *model.Proxy,
	subjectAltNames []string, crl string, trustDomainAliases []string, validateClient bool,
	tlsCertificates []*networking.ServerTLSSettings_TLSCertificate,
	allowInsecure bool,
) {
	applyToCommonTLSContext(tlsContext, proxy, subjectAltNames, crl, trustDomainAliases, validateClient, tlsCertificates, allowInsecure, false)
}

// ApplyToCommonTLSContextForGateway configures mounted Gateway certificates, including rotating file CRLs for supported agents.
func ApplyToCommonTLSContextForGateway(tlsContext *tls.CommonTlsContext, proxy *model.Proxy,
	subjectAltNames []string, crl string, trustDomainAliases []string, validateClient bool,
	tlsCertificates []*networking.ServerTLSSettings_TLSCertificate, allowInsecure bool,
) {
	fileCRL := proxy.IstioVersion != nil && proxy.VersionGreaterOrEqual(&model.IstioVersion{Major: 1, Minor: 33})
	applyToCommonTLSContext(tlsContext, proxy, subjectAltNames, crl, trustDomainAliases, validateClient, tlsCertificates, allowInsecure, fileCRL)
}

func applyToCommonTLSContext(tlsContext *tls.CommonTlsContext, proxy *model.Proxy,
	subjectAltNames []string, crl string, trustDomainAliases []string, validateClient bool,
	tlsCertificates []*networking.ServerTLSSettings_TLSCertificate, allowInsecure, fileCRL bool,
) {
	sdsSecretConfigs := make([]*tls.SdsSecretConfig, 0)
	customFileSDSServer := proxy.Metadata.Raw[security.CredentialFileMetaDataName] == "true"
	// Envoy does not support client validation using multiple CA certificates when multiple certificates are provided.
	// So we only use what's provided in the ServerTLSSettings.
	caCert := proxy.Metadata.TLSServerRootCert

	// These are certs being mounted from within the pod. Rather than reading directly in Envoy,
	// which does not support rotation, we will serve them over SDS by reading the files.
	// We should check if these certs have values, if yes we should use them or otherwise fall back to defaults.
	if len(tlsCertificates) > 0 {
		for _, cert := range tlsCertificates {
			res := security.SdsCertificateConfig{
				CertificatePath:   cert.ServerCertificate,
				PrivateKeyPath:    cert.PrivateKey,
				CaCertificatePath: caCert,
			}
			sdsSecretConfigs = append(sdsSecretConfigs, constructSdsSecretConfig(res.GetResourceName(), SDSDefaultResourceName, customFileSDSServer))
		}
	} else {
		res := security.SdsCertificateConfig{
			CertificatePath:   proxy.Metadata.TLSServerCertChain,
			PrivateKeyPath:    proxy.Metadata.TLSServerKey,
			CaCertificatePath: caCert,
		}
		sdsSecretConfigs = append(sdsSecretConfigs, constructSdsSecretConfig(res.GetResourceName(), SDSDefaultResourceName, customFileSDSServer))
	}
	// TODO: if subjectAltName ends with *, create a prefix match as well.
	// TODO: if user explicitly specifies SANs - should we alter his explicit config by adding all spifee aliases?
	matchSAN := util.StringToExactMatch(subjectAltNames)
	if len(trustDomainAliases) > 0 {
		matchSAN = append(matchSAN, util.StringToPrefixMatch(AppendURIPrefixToTrustDomain(trustDomainAliases))...)
	}

	// configure server listeners with SDS.
	tlsContext.TlsCertificateSdsSecretConfigs = sdsSecretConfigs

	// configure client validation context with SDS if enabled.
	if validateClient {
		defaultValidationContext := &tls.CertificateValidationContext{
			MatchSubjectAltNames: matchSAN,
		}
		crlInSDS := fileCRL && caCert != "" && crl != ""
		if crl != "" && !crlInSDS {
			defaultValidationContext.Crl = &core.DataSource{
				Specifier: &core.DataSource_Filename{
					Filename: crl,
				},
			}
		}
		if allowInsecure {
			defaultValidationContext.TrustChainVerification = tls.CertificateValidationContext_ACCEPT_UNTRUSTED
		}
		caRes := security.SdsCertificateConfig{
			CaCertificatePath: caCert,
		}
		if crlInSDS {
			caRes.CRLPath = crl
		}
		tlsContext.ValidationContextType = &tls.CommonTlsContext_CombinedValidationContext{
			CombinedValidationContext: &tls.CommonTlsContext_CombinedCertificateValidationContext{
				DefaultValidationContext:         defaultValidationContext,
				ValidationContextSdsSecretConfig: constructSdsSecretConfig(caRes.GetRootResourceName(), SDSRootResourceName, customFileSDSServer),
			},
		}
	}
}

// constructSdsSecretConfig allows passing a file name and a fallback.
// If the filename is set, it is used and the customFileSDSServer flag is respected.
func constructSdsSecretConfig(maybeFileName string, fallbackName string, customFileSDSServer bool) *tls.SdsSecretConfig {
	if maybeFileName != "" && customFileSDSServer {
		return pm.ConstructSdsFilesSecretConfig(maybeFileName)
	}
	return pm.ConstructSdsSecretConfig(model.GetOrDefault(maybeFileName, fallbackName))
}

// normalizeCaCertCredentialName appends the "-cacert" suffix that istiod uses
// to distinguish a CA SDS resource. The suffix is used when looking up the
// secret, but we fallback to the unsuffixed name. We do not append the
// "-cacert" suffix given a few cases: The resource already contains the
// prefix, is not a Kubernetes Secret, or is an invalid secret type.
func normalizeCaCertCredentialName(name string) string {
	if name == "" ||
		strings.HasSuffix(name, SdsCaSuffix) ||
		strings.HasPrefix(name, credentials.KubernetesConfigMapTypeURI) ||
		strings.HasPrefix(name, security.SDSExternalCredentialPrefix) ||
		strings.HasPrefix(name, credentials.InvalidSecretTypeURI) {
		return name
	}
	return name + SdsCaSuffix
}

// ApplyCustomSDSToClientCommonTLSContext applies the customized sds to CommonTlsContext
func ApplyCustomSDSToClientCommonTLSContext(tlsContext *tls.CommonTlsContext,
	tlsOpts *networking.ClientTLSSettings, credentialSocketExist bool,
) {
	if tlsOpts.Mode == networking.ClientTLSSettings_MUTUAL && tlsOpts.CredentialName != "" {
		// create SDS config for gateway to fetch key/cert from agent.
		tlsContext.TlsCertificateSdsSecretConfigs = []*tls.SdsSecretConfig{
			ConstructSdsSecretConfigForCredential(tlsOpts.CredentialName, credentialSocketExist, nil),
		}
	}

	// If the InsecureSkipVerify is true, there is no need to configure CA Cert and SAN.
	if tlsOpts.GetInsecureSkipVerify().GetValue() {
		return
	}

	caCert := tlsOpts.CaCertCredentialName
	if caCert == "" {
		if tlsOpts.CredentialName == "" {
			return
		}
		caCert = tlsOpts.CredentialName + SdsCaSuffix
	} else {
		caCert = normalizeCaCertCredentialName(caCert)
	}

	// create SDS config for gateway to fetch certificate validation context
	// at gateway agent.
	defaultValidationContext := &tls.CertificateValidationContext{
		MatchSubjectAltNames: util.StringToExactMatch(tlsOpts.SubjectAltNames),
	}
	if tlsOpts.GetCaCrl() != "" {
		defaultValidationContext.Crl = &core.DataSource{
			Specifier: &core.DataSource_Filename{
				Filename: tlsOpts.GetCaCrl(),
			},
		}
	}
	tlsContext.ValidationContextType = &tls.CommonTlsContext_CombinedValidationContext{
		CombinedValidationContext: &tls.CommonTlsContext_CombinedCertificateValidationContext{
			DefaultValidationContext: defaultValidationContext,
			ValidationContextSdsSecretConfig: ConstructSdsSecretConfigForCaCredential(
				caCert, credentialSocketExist, nil),
		},
	}
}

// ApplyCredentialSDSToServerCommonTLSContext applies the credentialName sds (Gateway/DestinationRule) to CommonTlsContext
// Used for building both gateway/sidecar TLS context
func ApplyCredentialSDSToServerCommonTLSContext(tlsContext *tls.CommonTlsContext,
	tlsOpts *networking.ServerTLSSettings, credentialSocketExist bool, push *model.PushContext,
) {
	// create SDS config for gateway/sidecar to fetch key/cert from agent.
	caCert := tlsOpts.CredentialName + SdsCaSuffix
	if len(tlsOpts.CredentialNames) > 0 {
		// Handle multiple certificates for RSA and ECDSA
		tlsContext.TlsCertificateSdsSecretConfigs = make([]*tls.SdsSecretConfig, len(tlsOpts.CredentialNames))
		for i, name := range tlsOpts.CredentialNames {
			tlsContext.TlsCertificateSdsSecretConfigs[i] = ConstructSdsSecretConfigForCredential(name, credentialSocketExist, push)
		}
		// If MUTUAL, we only support one CA certificate for all credentialNames. Thus we use the first one as CA.
		caCert = tlsOpts.CredentialNames[0] + SdsCaSuffix
	} else {
		// Handle single certificate
		tlsContext.TlsCertificateSdsSecretConfigs = []*tls.SdsSecretConfig{
			ConstructSdsSecretConfigForCredential(tlsOpts.CredentialName, credentialSocketExist, push),
		}
	}
	if tlsOpts.CaCertCredentialName != "" {
		caCert = tlsOpts.CaCertCredentialName
	}

	// If tls mode is MUTUAL/OPTIONAL_MUTUAL, create SDS config for gateway/sidecar to fetch certificate validation context
	// at gateway agent. Otherwise, use the static certificate validation context config.
	if tlsOpts.Mode == networking.ServerTLSSettings_MUTUAL || tlsOpts.Mode == networking.ServerTLSSettings_OPTIONAL_MUTUAL {
		defaultValidationContext := &tls.CertificateValidationContext{
			MatchSubjectAltNames:  util.StringToExactMatch(tlsOpts.SubjectAltNames),
			VerifyCertificateSpki: tlsOpts.VerifyCertificateSpki,
			VerifyCertificateHash: tlsOpts.VerifyCertificateHash,
		}
		if tlsOpts.GetInsecureSkipVerify().GetValue() {
			defaultValidationContext.TrustChainVerification = tls.CertificateValidationContext_ACCEPT_UNTRUSTED
		}
		tlsContext.ValidationContextType = &tls.CommonTlsContext_CombinedValidationContext{
			CombinedValidationContext: &tls.CommonTlsContext_CombinedCertificateValidationContext{
				DefaultValidationContext:         defaultValidationContext,
				ValidationContextSdsSecretConfig: ConstructSdsSecretConfigForCredential(caCert, credentialSocketExist, push),
			},
		}
	} else if len(tlsOpts.SubjectAltNames) > 0 {
		tlsContext.ValidationContextType = &tls.CommonTlsContext_ValidationContext{
			ValidationContext: &tls.CertificateValidationContext{
				MatchSubjectAltNames: util.StringToExactMatch(tlsOpts.SubjectAltNames),
			},
		}
	}
}

func EnforceGoCompliance(ctx *gotls.Config) {
	pm.EnforceGoCompliance(ctx)
}

// MinMLDSAProxyVersion is the first proxy version whose BoringSSL knows the ML-DSA signature algorithm
// names. Older proxies NACK a TLS context that lists them.
var MinMLDSAProxyVersion = &model.IstioVersion{Major: 1, Minor: 31, Patch: 2}

// ApplyMeshSignatureAlgorithms sets the mesh signature algorithms on a TLS context istiod sends to a proxy.
// Proxies older than MinMLDSAProxyVersion keep Envoy's defaults. A nil version is treated as the latest,
// matching ParseIstioVersion.
func ApplyMeshSignatureAlgorithms(ctx *tls.CommonTlsContext, version *model.IstioVersion) {
	if version != nil && version.Compare(MinMLDSAProxyVersion) < 0 {
		return
	}

	pm.ApplyMeshSignatureAlgorithms(ctx)
}

func EnforceCompliance(ctx *tls.CommonTlsContext) {
	pm.EnforceCompliance(ctx)
}
