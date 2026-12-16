// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xds

import (
	"strings"
	"testing"

	"istio.io/istio/pilot/pkg/model"
)

func TestRecordXDSClientsDoesNotRetainDisconnectedVersions(t *testing.T) {
	const version = "1.0.0-test-record-xds-clients"

	recordXDSClients(version, 1)
	recordXDSClients(version, 1)
	if got, ok := trackedXDSClients(version); !ok || got != 2 {
		t.Fatalf("tracked clients for %q = %v (present %v), want 2", version, got, ok)
	}

	recordXDSClients(version, -1)
	if got, ok := trackedXDSClients(version); !ok || got != 1 {
		t.Fatalf("tracked clients for %q = %v (present %v), want 1", version, got, ok)
	}

	recordXDSClients(version, -1)
	if _, ok := trackedXDSClients(version); ok {
		t.Fatalf("version %q still tracked after all clients disconnected", version)
	}
}

func TestVersionLabel(t *testing.T) {
	cases := []struct {
		version string
		want    string
	}{
		{"", ""},
		{"1.32.1", "1.32.1"},
		{"1.32.1-distroless", "1.32.1-distroless"},
		{"1.33-alpha.0123456789abcdef0123456789abcdef01234567", "1.33-alpha.0123456789abcdef0123456789abcdef01234567"},
		{strings.Repeat("1", model.MaxIstioVersionLength), strings.Repeat("1", model.MaxIstioVersionLength)},
		{strings.Repeat("1", model.MaxIstioVersionLength+1), unknownVersionLabel},
		{strings.Repeat("A", 3<<20), unknownVersionLabel},
		{"1.32.1 with spaces", unknownVersionLabel},
		{"-1.32.1", unknownVersionLabel},
		{"1.32.1\n", unknownVersionLabel},
	}
	for _, tt := range cases {
		if got := versionLabel(tt.version); got != tt.want {
			t.Errorf("versionLabel(%.40q) = %.40q, want %q", tt.version, got, tt.want)
		}
	}
}

func TestRecordXDSClientsBoundsVersionLabel(t *testing.T) {
	huge := strings.Repeat("A", 1<<20)
	other := strings.Repeat("B", 1<<20)

	recordXDSClients(huge, 1)
	recordXDSClients(other, 1)
	if _, ok := trackedXDSClients(huge); ok {
		t.Fatalf("raw oversized version must not be tracked")
	}
	if got, ok := trackedXDSClients(unknownVersionLabel); !ok || got != 2 {
		t.Fatalf("tracked clients for %q = %v (present %v), want 2", unknownVersionLabel, got, ok)
	}

	recordXDSClients(huge, -1)
	recordXDSClients(other, -1)
	if _, ok := trackedXDSClients(unknownVersionLabel); ok {
		t.Fatalf("%q still tracked after all clients disconnected", unknownVersionLabel)
	}
}

func trackedXDSClients(version string) (float64, bool) {
	xdsClientTrackerMutex.Lock()
	defer xdsClientTrackerMutex.Unlock()
	v, ok := xdsClientTracker[version]
	return v, ok
}
