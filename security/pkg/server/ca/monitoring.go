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

package ca

import (
	"istio.io/istio/pkg/monitoring"
	caerror "istio.io/istio/security/pkg/pki/error"
)

const (
	errorlabel = "error"
)

var (
	errorTag = monitoring.CreateLabel(errorlabel)

	csrCounts = monitoring.NewSum(
		"citadel_server_csr_count",
		"The number of CSRs received by Citadel server.",
	)

	authnErrorCounts = monitoring.NewSum(
		"citadel_server_authentication_failure_count",
		"The number of authentication failures.",
	)

	authnBackendErrorCounts = monitoring.NewSum(
		"citadel_server_authentication_backend_failures_total",
		"The number of authentication failures caused by backend errors.",
	)

	csrParsingErrorCounts = monitoring.NewSum(
		"citadel_server_csr_parsing_err_count",
		"The number of errors occurred when parsing the CSR.",
	)

	idExtractionErrorCounts = monitoring.NewSum(
		"citadel_server_id_extraction_err_count",
		"The number of errors occurred when extracting the ID from CSR.",
	)

	certSignErrorCounts = monitoring.NewSum(
		"citadel_server_csr_sign_err_count",
		"The number of errors occurred when signing the CSR.",
	)

	successCounts = monitoring.NewSum(
		"citadel_server_success_cert_issuance_count",
		"The number of certificates issuances that have succeeded.",
	)

	rootCertExpiryTimestamp = monitoring.NewGauge(
		"citadel_server_root_cert_expiry_timestamp",
		"The unix timestamp, in seconds, when the root cert will expire.",
	)
	rootCertExpirySeconds = monitoring.NewDerivedGauge(
		"citadel_server_root_cert_expiry_seconds",
		"The time remaining, in seconds, before the root cert will expire. "+
			"A negative value indicates the cert is expired.",
	)
	crlNextUpdateTimestamp = monitoring.NewGauge(
		"citadel_server_crl_next_update_timestamp",
		"The earliest nextUpdate, as a unix timestamp in seconds, of the plugged-in CA CRLs. 0 if there is no CRL or it has no nextUpdate.",
	)
	certChainExpiryTimestamp = monitoring.NewGauge(
		"citadel_server_cert_chain_expiry_timestamp",
		"The unix timestamp, in seconds, when Istio generated cert chain will expire.",
	)
	certChainExpirySeconds = monitoring.NewDerivedGauge(
		"citadel_server_cert_chain_expiry_seconds",
		"The time remaining, in seconds, before the Istio Generated cert chain will expire. "+
			"A negative value indicates the cert is expired.",
	)
)

// monitoringMetrics are counters for certificate signing related operations.
type monitoringMetrics struct {
	CSR               monitoring.Metric
	AuthnError        monitoring.Metric
	AuthnBackendError monitoring.Metric
	Success           monitoring.Metric
	CSRError          monitoring.Metric
	IDExtractionError monitoring.Metric
	certSignErrors    monitoring.Metric
}

// newMonitoringMetrics creates a new monitoringMetrics.
func newMonitoringMetrics() monitoringMetrics {
	return monitoringMetrics{
		CSR:               csrCounts,
		AuthnError:        authnErrorCounts,
		AuthnBackendError: authnBackendErrorCounts,
		Success:           successCounts,
		CSRError:          csrParsingErrorCounts,
		IDExtractionError: idExtractionErrorCounts,
		certSignErrors:    certSignErrorCounts,
	}
}

func (m *monitoringMetrics) GetCertSignError(err string) monitoring.Metric {
	return m.certSignErrors.With(errorTag.Value(err))
}

func (m *monitoringMetrics) initCounters() {
	m.CSR.Record(0)
	m.AuthnError.Record(0)
	m.AuthnBackendError.Record(0)
	m.Success.Record(0)
	for _, errType := range []caerror.ErrType{
		caerror.CANotReady,
		caerror.CSRError,
		caerror.TTLError,
		caerror.CertGenError,
	} {
		m.GetCertSignError(caerror.NewError(errType, nil).ErrorType()).Record(0)
	}
}
