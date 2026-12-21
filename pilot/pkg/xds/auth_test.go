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

package xds

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/test/util/assert"
)

func TestAuthenticationFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want codes.Code
	}{
		{
			name: "backend failure",
			err:  fmt.Errorf("authentication failure: %w", security.ErrAuthBackend),
			want: codes.Unavailable,
		},
		{
			name: "rejected credentials",
			err:  errors.New("authentication failure"),
			want: codes.Unauthenticated,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, status.Code(authenticationFailure(tt.err)), tt.want)
		})
	}
}
