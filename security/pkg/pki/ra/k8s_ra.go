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

package ra

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"fmt"
	"strings"
	"sync"
	"time"

	cert "k8s.io/api/certificates/v1"
	clientset "k8s.io/client-go/kubernetes"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/security/pkg/k8s/chiron"
	"istio.io/istio/security/pkg/pki/ca"
	raerror "istio.io/istio/security/pkg/pki/error"
	"istio.io/istio/security/pkg/pki/util"
)

// KubernetesRA integrated with an external CA using Kubernetes CSR API
type KubernetesRA struct {
	csrInterface                 clientset.Interface
	keyCertBundle                *util.KeyCertBundle
	raOpts                       *IstioRAOptions
	caCertificatesFromMeshConfig map[string]string
	certSignerNamespaceMap       map[string]string
	certSignerDomain             string
	// mutex protects the R/W to caCertificatesFromMeshConfig and certSignerNamespaceMap.
	mutex sync.RWMutex
}

var pkiRaLog = log.RegisterScope("pkira", "Istiod RA log")

// NewKubernetesRA : Create a RA that interfaces with K8S CSR CA
func NewKubernetesRA(raOpts *IstioRAOptions) (*KubernetesRA, error) {
	keyCertBundle, err := util.NewKeyCertBundleWithRootCertFromFile(raOpts.CaCertFile)
	if err != nil {
		return nil, raerror.NewError(raerror.CAInitFail, fmt.Errorf("error processing Certificate Bundle for Kubernetes RA"))
	}
	istioRA := &KubernetesRA{
		csrInterface:                 raOpts.K8sClient,
		raOpts:                       raOpts,
		keyCertBundle:                keyCertBundle,
		certSignerDomain:             raOpts.CertSignerDomain,
		caCertificatesFromMeshConfig: make(map[string]string),
		certSignerNamespaceMap:       make(map[string]string),
	}
	return istioRA, nil
}

func (r *KubernetesRA) kubernetesSign(ctx context.Context, csrPEM []byte, caCertFile string, certSigner string,
	requestedLifetime time.Duration,
) ([]byte, error) {
	certSignerDomain := r.certSignerDomain
	if certSignerDomain == "" && certSigner != "" {
		return nil, raerror.NewError(raerror.CertGenError, fmt.Errorf("certSignerDomain is required for signer %s", certSigner))
	}
	if certSignerDomain != "" && certSigner != "" {
		certSigner = certSignerDomain + "/" + certSigner
	} else {
		certSigner = r.raOpts.CaSigner
	}
	csr, err := util.ParsePemEncodedCSR(csrPEM)
	if err != nil {
		return nil, raerror.NewError(raerror.CSRError, err)
	}

	usages := []cert.KeyUsage{cert.UsageDigitalSignature}
	// ML-DSA keys are signature-only and cannot be used for key encipherment.
	if _, isMLDSA := csr.PublicKey.(*mldsa.PublicKey); !isMLDSA {
		usages = append(usages, cert.UsageKeyEncipherment)
	}

	usages = append(usages, cert.UsageServerAuth, cert.UsageClientAuth)
	certChain, _, err := chiron.SignCSRK8s(ctx, r.csrInterface, csrPEM, certSigner, usages, "", caCertFile, true, false, requestedLifetime)
	if err != nil {
		return nil, raerror.NewError(raerror.CertGenError, err)
	}
	return certChain, err
}

// Sign takes a PEM-encoded CSR and cert opts, and returns a certificate signed by k8s CA.
func (r *KubernetesRA) Sign(csrPEM []byte, certOpts ca.CertOpts) ([]byte, error) {
	lifetime, err := preSign(r.raOpts, csrPEM, certOpts.SubjectIDs, certOpts.TTL, certOpts.ForCA)
	if err != nil {
		return nil, err
	}

	if err := r.authorizeCertSigner(csrPEM, certOpts.CertSigner); err != nil {
		return nil, err
	}

	certSigner := certOpts.CertSigner
	// Always send the lifetime resolved by preSign. A zero lifetime would leave
	// expirationSeconds unset on the CSR and let the signer pick its own default.
	return r.kubernetesSign(context.Background(), csrPEM, r.raOpts.CaCertFile, certSigner, lifetime)
}

// SignWithCertChain is similar to Sign but returns the leaf cert and the entire cert chain.
// root cert comes from two sources, order matters:
// 1. Specified in mesh config
// 2. Extract from the cert-chain signed by the CSR signer.
// If no root cert can be found from either of the two sources, error returned.
// There are several possible situations:
// 1. root cert is specified in mesh config and is empty in signed cert chain, in this case
// we verify the signed cert chain against the root cert from mesh config and append the
// root cert into the cert chain.
// 2. root cert is specified in mesh config and also can be extracted in signed cert chain, in this
// case we verify the signed cert chain against the root cert from mesh config and append it
// into the cert chain if the two root certs are different. This is typical when
// the returned cert chain only contains the intermediate CA.
// 3. root cert is not specified in mesh config but can be extracted in signed cert chain, in this case
// we verify the signed cert chain against the root cert and return the cert chain directly.
func (r *KubernetesRA) SignWithCertChain(csrPEM []byte, certOpts ca.CertOpts) ([]string, error) {
	cert, err := r.Sign(csrPEM, certOpts)
	if err != nil {
		return nil, err
	}
	chainPem := r.GetCAKeyCertBundle().GetCertChainPem()
	if len(chainPem) > 0 {
		cert = append(cert, chainPem...)
	}
	respCertChain := []string{string(cert)}
	var possibleRootCert, rootCertFromMeshConfig, rootCertFromCertChain []byte
	certSigner := r.certSignerDomain + "/" + certOpts.CertSigner
	if len(r.GetCAKeyCertBundle().GetRootCertPem()) == 0 {
		rootCertFromCertChain, err = util.FindRootCertFromCertificateChainBytes(cert)
		if err != nil {
			pkiRaLog.Infof("failed to find root cert from signed cert-chain (%v)", err.Error())
		}
		rootCertFromMeshConfig, err = r.GetRootCertFromMeshConfig(certSigner)
		if err != nil {
			pkiRaLog.Infof("failed to find root cert from mesh config (%v)", err.Error())
		}
		if rootCertFromMeshConfig != nil {
			possibleRootCert = rootCertFromMeshConfig
		} else if rootCertFromCertChain != nil {
			possibleRootCert = rootCertFromCertChain
		}
		if possibleRootCert == nil {
			return nil, raerror.NewError(raerror.CSRError, fmt.Errorf("failed to find root cert from either signed cert-chain or mesh config"))
		}
		if verifyErr := util.VerifyCertificate(nil, cert, possibleRootCert, nil); verifyErr != nil {
			return nil, raerror.NewError(raerror.CSRError, fmt.Errorf("root cert from signed cert-chain is invalid (%v)", verifyErr))
		}
		if !bytes.Equal(possibleRootCert, rootCertFromCertChain) {
			respCertChain = append(respCertChain, string(possibleRootCert))
		}
	}
	return respCertChain, nil
}

// GetCAKeyCertBundle returns the KeyCertBundle for the CA.
func (r *KubernetesRA) GetCAKeyCertBundle() *util.KeyCertBundle {
	return r.keyCertBundle
}

func (r *KubernetesRA) SetCACertificatesFromMeshConfig(caCertificates []*meshconfig.MeshConfig_CertificateData) {
	r.mutex.Lock()
	for _, pemCert := range caCertificates {
		// TODO:  take care of spiffe bundle format as well
		cert := pemCert.GetPem()
		certSigners := pemCert.CertSigners
		if len(certSigners) != 0 {
			certSigner := strings.Join(certSigners, ",")
			if cert != "" {
				r.caCertificatesFromMeshConfig[certSigner] = cert
			}
		}
	}
	r.mutex.Unlock()
}

// authorizeCertSigner enforces cert_signer_namespace_map. Requests for the default signer (empty
// certSigner) are always allowed. Requests for any other signer require every identity in the CSR
// (i.e. every identity the issued certificate will carry) to be a SPIFFE ID whose namespace is
// mapped to the requested signer. Checking the CSR rather than the caller identities prevents a
// caller holding identities in multiple namespaces from using one namespace's signer for another.
// The trust domain of the identities is not considered.
func (r *KubernetesRA) authorizeCertSigner(csrPEM []byte, certSigner string) error {
	r.mutex.RLock()
	nsMap := r.certSignerNamespaceMap
	r.mutex.RUnlock()
	if len(nsMap) == 0 || certSigner == "" {
		return nil
	}
	csr, err := util.ParsePemEncodedCSR(csrPEM)
	if err != nil {
		return raerror.NewError(raerror.CSRError, err)
	}
	csrIDs, err := util.ExtractIDs(csr.Extensions)
	if err != nil {
		return raerror.NewError(raerror.CSRError, err)
	}
	if len(csrIDs) == 0 {
		return raerror.NewError(raerror.CSRError,
			fmt.Errorf("cert signer namespace map is set but CSR has no identities"))
	}
	for _, csrID := range csrIDs {
		id, err := spiffe.ParseIdentity(csrID)
		if err != nil {
			return raerror.NewError(raerror.CSRError,
				fmt.Errorf("failed to parse SPIFFE identity %q: %v", csrID, err))
		}
		authorized, ok := nsMap[id.Namespace]
		if !ok {
			return raerror.NewError(raerror.PermissionDenied,
				fmt.Errorf("namespace %q is not authorized for signer %q by cert_signer_namespace_map", id.Namespace, certSigner))
		}
		if certSigner != authorized {
			return raerror.NewError(raerror.PermissionDenied,
				fmt.Errorf("namespace %q requested signer %q but is authorized for %q",
					id.Namespace, certSigner, authorized))
		}
	}
	return nil
}

func (r *KubernetesRA) SetCertSignerNamespaceMap(m map[string]string) {
	r.mutex.Lock()
	r.certSignerNamespaceMap = m
	r.mutex.Unlock()
}

func (r *KubernetesRA) GetRootCertFromMeshConfig(signerName string) ([]byte, error) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	caCertificates := r.caCertificatesFromMeshConfig
	if len(caCertificates) == 0 {
		return nil, fmt.Errorf("no caCertificates defined in mesh config")
	}
	for signers, caCertificate := range caCertificates {
		signerList := strings.Split(signers, ",")
		if len(signerList) == 0 {
			continue
		}
		for _, signer := range signerList {
			if signer == signerName {
				return []byte(caCertificate), nil
			}
		}
	}
	return nil, fmt.Errorf("failed to find root cert for signer: %v in mesh config", signerName)
}
