//go:build integ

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
	"context"
	"fmt"
	"time"

	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/util/retry"
)

// WaitForStats waits until a pod matching selector returns a response on port/path that satisfies match.
func WaitForStats(t framework.TestContext, namespace, selector string, port int, path string, match func([]byte) bool) {
	t.Helper()
	c := t.Clusters().Default()
	retry.UntilSuccessOrFail(t, func() error {
		pods, err := c.PodsForSelector(context.TODO(), namespace, selector)
		if err != nil {
			return err
		}
		for _, p := range pods.Items {
			body, err := c.EnvoyDoWithPort(context.TODO(), p.Name, p.Namespace, "GET", path, port)
			if err != nil {
				return err
			}
			if match(body) {
				return nil
			}
		}
		return fmt.Errorf("no pod in %s with %s has matching stats on :%d/%s", namespace, selector, port, path)
	}, retry.Timeout(time.Minute), retry.Delay(2*time.Second))
}
