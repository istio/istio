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

package proxystatus

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest/fake"
	cmdtesting "k8s.io/kubectl/pkg/cmd/testing"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"istio.io/api/annotation"
	"istio.io/api/label"
	"istio.io/istio/istioctl/pkg/cli"
	"istio.io/istio/istioctl/pkg/clioptions"
	"istio.io/istio/istioctl/pkg/multixds"
	"istio.io/istio/istioctl/pkg/util/testutil"
	"istio.io/istio/istioctl/pkg/xds"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/test/util/assert"
)

type execTestCase struct {
	args     []string
	revision string
	noIstiod bool

	// Typically use one of the three
	expectedOutput string // Expected constant output
	expectedString string // String output is expected to contain

	wantException bool

	// Optionally set verbosity for the test (for future expansion)
	verbosity int
}

func TestProxyStatus(t *testing.T) {
	cases := []execTestCase{
		{ // case 0, with no Istiod instance
			args:           []string{},
			noIstiod:       true,
			expectedOutput: "Error: no running Istio pods in \"istio-system\"\n",
			wantException:  true,
		},
		{ // case 1, with Istiod instance but no proxies
			args:           []string{},
			expectedOutput: "NAME     CLUSTER     ISTIOD     VERSION     SUBSCRIBED TYPES\n",
			wantException:  false,
		},
		{ // case 2: supplying nonexistent pod name should result in error with flag
			args:          strings.Split("deployment/random-gibberish", " "),
			wantException: true,
		},
		{ // case 3: supplying nonexistent deployment name
			args:          strings.Split("deployment/random-gibberish.default", " "),
			wantException: true,
		},
		{ // case 4: supplying nonexistent deployment name in nonexistent namespace
			args:          strings.Split("deployment/random-gibberish.bogus", " "),
			wantException: true,
		},
		{ // case 5: supplying nonexistent pod name should result in error
			args:          strings.Split("random-gibberish-podname-61789237418234", " "),
			wantException: true,
		},
		{ // case 6: new --revision argument, but no proxies
			args:           strings.Split("--revision canary", " "),
			expectedOutput: "NAME     CLUSTER     ISTIOD     VERSION     SUBSCRIBED TYPES\n",
			revision:       "canary",
			wantException:  false,
		},
		{ // case 7: supplying type that doesn't select pods should fail
			args:          strings.Split("serviceaccount/sleep", " "),
			wantException: true,
		},
		{ // case 8: unsupported output format value should fail
			args:          strings.Split("-o invalid-format", " "),
			wantException: true,
		},
		{ // case 9: JSON format outputs empty object when no proxies are present
			args:           strings.Split("-o json", " "),
			expectedOutput: "{\n\n}\n",
			wantException:  false,
		},
	}
	multixds.GetXdsResponse = func(_ *discovery.DiscoveryRequest, _ string, _ string, _ clioptions.CentralControlPlaneOptions, _ []grpc.DialOption,
	) (*discovery.DiscoveryResponse, error) {
		return &discovery.DiscoveryResponse{}, nil
	}
	t.Cleanup(func() {
		multixds.GetXdsResponse = xds.GetXdsResponse
	})

	for i, c := range cases {
		t.Run(fmt.Sprintf("case %d %s", i, strings.Join(c.args, " ")), func(t *testing.T) {
			if c.revision == "" {
				c.revision = "default"
			}
			ctx := cli.NewFakeContext(&cli.NewFakeContextOption{
				IstioNamespace: "istio-system",
			})
			if !c.noIstiod {
				client, err := ctx.CLIClientWithRevision(c.revision)
				assert.NoError(t, err)
				_, err = client.Kube().CoreV1().Pods("istio-system").Create(context.TODO(), &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "istiod-test",
						Namespace: "istio-system",
						Labels: map[string]string{
							"app":                 "istiod",
							label.IoIstioRev.Name: c.revision,
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				}, metav1.CreateOptions{})
				assert.NoError(t, err)
				_, err = client.Kube().CoreV1().ConfigMaps("istio-system").Create(context.TODO(),
					testutil.RootCertConfigMap(t, "istio-system", ""), metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			verifyExecTestOutput(t, XdsStatusCommand(ctx), c)
		})
	}
}

func TestProxyStatusPodRevision(t *testing.T) {
	cases := []struct {
		name string
		args []string
		// revision passed to the --revision flag
		flagRevision string
		// revision the pod was injected with
		podRevision string
		wantWarning bool
	}{
		{
			name:        "revision flag unset",
			args:        []string{"sidecar-pod"},
			podRevision: "canary",
			wantWarning: false,
		},
		{
			name:         "revision flag matches pod revision",
			args:         []string{"sidecar-pod", "--revision", "canary"},
			flagRevision: "canary",
			podRevision:  "canary",
			wantWarning:  false,
		},
		{
			name:         "revision flag differs from pod revision",
			args:         []string{"sidecar-pod", "--revision", "default"},
			flagRevision: "default",
			podRevision:  "canary",
			wantWarning:  true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := cli.NewFakeContext(&cli.NewFakeContextOption{
				Namespace:      "default",
				IstioNamespace: "istio-system",
			})
			// The fake context keeps one client per revision, each with its own object store. The command may look the
			// pod up with any of these revisions, so the pod has to exist in all of them.
			for _, rev := range []string{"", "default", c.flagRevision, c.podRevision} {
				client, err := ctx.CLIClientWithRevision(rev)
				assert.NoError(t, err)
				_, err = client.Kube().CoreV1().Pods("default").Create(context.TODO(), &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "sidecar-pod",
						Namespace: "default",
						Annotations: map[string]string{
							annotation.SidecarStatus.Name: fmt.Sprintf(`{"revision":%q}`, c.podRevision),
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				}, metav1.CreateOptions{})
				if !apierrors.IsAlreadyExists(err) {
					assert.NoError(t, err)
				}
			}

			var out bytes.Buffer
			cmd := XdsStatusCommand(ctx)
			cmd.SetArgs(c.args)
			cmd.SilenceUsage = true
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			// The fake client cannot talk to the sidecar, so the command is expected to fail after the revision
			// handling, which is the part under test.
			_ = cmd.Execute()

			output := out.String()
			wantWarningMsg := `Pod default/sidecar-pod is injected by control plane revision "canary", ignoring --revision "default"`
			if !strings.Contains(output, "could not contact sidecar") {
				t.Fatalf("expected the command to reach the sidecar, got output %q", output)
			}
			if gotWarning := strings.Contains(output, wantWarningMsg); gotWarning != c.wantWarning {
				t.Fatalf("wantWarning=%v, got output %q", c.wantWarning, output)
			}
		})
	}
}

func verifyExecTestOutput(t *testing.T, cmd *cobra.Command, c execTestCase) {
	t.Helper()

	var out bytes.Buffer
	args := c.args
	// If verbosity is set, inject it into the args for the command
	if c.verbosity > 0 {
		args = append(args, fmt.Sprintf("--verbosity=%d", c.verbosity))
	}
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	fErr := cmd.Execute()
	output := out.String()

	if c.expectedOutput != "" && c.expectedOutput != output {
		t.Fatalf("Unexpected output for 'istioctl %s' (verbosity=%d)\n got: %q\nwant: %q", strings.Join(args, " "), c.verbosity, output, c.expectedOutput)
	}

	if c.expectedString != "" && !strings.Contains(output, c.expectedString) {
		t.Fatalf("Output didn't match for '%s %s' (verbosity=%d)\n got %v\nwant: %v", cmd.Name(), strings.Join(args, " "), c.verbosity, output, c.expectedString)
	}

	if c.wantException {
		if fErr == nil {
			t.Fatalf("Wanted an exception for 'istioctl %s' (verbosity=%d), didn't get one, output was %q",
				strings.Join(args, " "), c.verbosity, output)
		}
	} else {
		if fErr != nil {
			t.Fatalf("Unwanted exception for 'istioctl %s' (verbosity=%d): %v", strings.Join(args, " "), c.verbosity, fErr)
		}
	}
}

func init() {
	cli.MakeKubeFactory = func(k kube.CLIClient) cmdutil.Factory {
		tf := cmdtesting.NewTestFactory()
		_, _, codec := cmdtesting.NewExternalScheme()
		tf.UnstructuredClient = &fake.RESTClient{
			NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer,
			Resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     cmdtesting.DefaultHeader(),
				Body: cmdtesting.ObjBody(codec,
					cmdtesting.NewInternalType("", "", "foo")),
			},
		}
		return tf
	}
}
