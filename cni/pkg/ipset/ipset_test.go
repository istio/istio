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

package ipset

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/mock"

	"istio.io/istio/pkg/test/util/assert"
)

var (
	testV4 = netip.MustParseAddr("10.0.0.12")
	testV6 = netip.MustParseAddr("fd00::12")
)

const testProto = uint8(6)

// With IPv6 disabled there is no v6 set, so IPv6 addresses must be skipped
// instead of being sent to a set with an empty name (which fails with ENOENT).
func TestIPv6DisabledSkipsIPv6Addresses(t *testing.T) {
	deps := FakeNLDeps()
	deps.On("ipsetIPHashCreate", "foo-v4", false).Return(nil)
	set, err := NewIPSet("foo", false, deps)
	assert.NoError(t, err)
	assert.Equal(t, set.V6Name, "")

	deps.On("addIP", "foo-v4", testV4, testProto, "uid", true).Return(nil)
	deps.On("deleteIP", "foo-v4", testV4, testProto).Return(nil)
	deps.On("clearEntriesWithIP", "foo-v4", testV4).Return(nil)
	deps.On("clearEntriesWithIPAndComment", "foo-v4", testV4, "uid").Return("", nil)
	// What netlink returns for a set that does not exist.
	noSet := errors.New("no such file or directory")
	deps.On("addIP", "", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(noSet).Maybe()
	deps.On("deleteIP", "", mock.Anything, mock.Anything).Return(noSet).Maybe()
	deps.On("clearEntriesWithIP", "", mock.Anything).Return(noSet).Maybe()
	deps.On("clearEntriesWithIPAndComment", "", mock.Anything, mock.Anything).Return("", noSet).Maybe()

	for _, ip := range []netip.Addr{testV4, testV6} {
		assert.NoError(t, set.AddIP(ip, testProto, "uid", true))
		assert.NoError(t, set.DeleteIP(ip, testProto))
		assert.NoError(t, set.ClearEntriesWithIP(ip))
		_, err := set.ClearEntriesWithIPAndComment(ip, "uid")
		assert.NoError(t, err)
	}

	deps.AssertExpectations(t)
	deps.AssertNotCalled(t, "addIP", "", testV6, testProto, "uid", true)
	deps.AssertNotCalled(t, "deleteIP", "", testV6, testProto)
	deps.AssertNotCalled(t, "clearEntriesWithIP", "", testV6)
	deps.AssertNotCalled(t, "clearEntriesWithIPAndComment", "", testV6, "uid")
}

func TestIPv6EnabledUsesIPv6Set(t *testing.T) {
	deps := FakeNLDeps()
	deps.On("ipsetIPHashCreate", "foo-v4", false).Return(nil)
	deps.On("ipsetIPHashCreate", "foo-v6", true).Return(nil)
	set, err := NewIPSet("foo", true, deps)
	assert.NoError(t, err)

	deps.On("addIP", "foo-v6", testV6, testProto, "uid", true).Return(nil)
	deps.On("deleteIP", "foo-v6", testV6, testProto).Return(nil)
	deps.On("clearEntriesWithIP", "foo-v6", testV6).Return(nil)
	deps.On("clearEntriesWithIPAndComment", "foo-v6", testV6, "uid").Return("", nil)

	assert.NoError(t, set.AddIP(testV6, testProto, "uid", true))
	assert.NoError(t, set.DeleteIP(testV6, testProto))
	assert.NoError(t, set.ClearEntriesWithIP(testV6))
	_, err = set.ClearEntriesWithIPAndComment(testV6, "uid")
	assert.NoError(t, err)

	deps.AssertExpectations(t)
}
