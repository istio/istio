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

package util

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"strings"
)

// KeyAlgorithm names the algorithm and parameters of a generated private key.
type KeyAlgorithm string

const (
	KeyAlgorithmRSA2048   KeyAlgorithm = "RSA_2048"
	KeyAlgorithmRSA3072   KeyAlgorithm = "RSA_3072"
	KeyAlgorithmRSA4096   KeyAlgorithm = "RSA_4096"
	KeyAlgorithmECDSAP256 KeyAlgorithm = "ECDSA_P256"
	KeyAlgorithmECDSAP384 KeyAlgorithm = "ECDSA_P384"
	KeyAlgorithmMLDSA44   KeyAlgorithm = "ML_DSA_44"
	KeyAlgorithmMLDSA65   KeyAlgorithm = "ML_DSA_65"
	KeyAlgorithmMLDSA87   KeyAlgorithm = "ML_DSA_87"
)

var validKeyAlgorithms = []KeyAlgorithm{
	KeyAlgorithmRSA2048, KeyAlgorithmRSA3072, KeyAlgorithmRSA4096,
	KeyAlgorithmECDSAP256, KeyAlgorithmECDSAP384,
	KeyAlgorithmMLDSA44, KeyAlgorithmMLDSA65, KeyAlgorithmMLDSA87,
}

// ParseKeyAlgorithm returns the KeyAlgorithm named by s, or an error listing the valid values.
func ParseKeyAlgorithm(s string) (KeyAlgorithm, error) {
	for _, a := range validKeyAlgorithms {
		if string(a) == s {
			return a, nil
		}
	}

	valid := make([]string, 0, len(validKeyAlgorithms))
	for _, a := range validKeyAlgorithms {
		valid = append(valid, string(a))
	}

	return "", fmt.Errorf("unsupported key algorithm %q, valid values are %s", s, strings.Join(valid, ", "))
}

// GenerateKey generates a new private key of the algorithm.
func (a KeyAlgorithm) GenerateKey() (crypto.Signer, error) {
	switch a {
	case KeyAlgorithmRSA2048:
		return rsa.GenerateKey(rand.Reader, 2048)
	case KeyAlgorithmRSA3072:
		return rsa.GenerateKey(rand.Reader, 3072)
	case KeyAlgorithmRSA4096:
		return rsa.GenerateKey(rand.Reader, 4096)
	case KeyAlgorithmECDSAP256:
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case KeyAlgorithmECDSAP384:
		return ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case KeyAlgorithmMLDSA44:
		return mldsa.GenerateKey(mldsa.MLDSA44())
	case KeyAlgorithmMLDSA65:
		return mldsa.GenerateKey(mldsa.MLDSA65())
	case KeyAlgorithmMLDSA87:
		return mldsa.GenerateKey(mldsa.MLDSA87())
	default:
		_, err := ParseKeyAlgorithm(string(a))
		return nil, err
	}
}
