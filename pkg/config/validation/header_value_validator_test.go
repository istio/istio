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

package validation

import "testing"

func TestValidateHeaderValueQuotedArg(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "paren inside quoted array element", value: `%REQ(["a)b"])%`},
		{name: "escaped quote and paren inside quoted array element", value: `%REQ(["a\\\")b"])%`},
		{name: "multiple quoted elements with paren", value: `%REQ(["a)b", "c)d"])%`},
		{name: "unquoted argument", value: `%DOWNSTREAM_PEER_CERT_V_END(%b %d %H:%M:%S %Y %Z)%`},
		{name: "unterminated quoted array element", value: `%REQ(["foo)%`, wantErr: true},
		{name: "unterminated quoted array", value: `%REQ(["foo"]%`, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHTTPHeaderValue(tc.value)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateHTTPHeaderValue(%q) = nil, want an error", tc.value)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateHTTPHeaderValue(%q) = %v, want nil", tc.value, err)
			}
		})
	}
}
