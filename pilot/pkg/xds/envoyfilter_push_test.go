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
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestEnvoyFilterScopedXdsPushes(t *testing.T) {
	test.SetForTest(t, &features.EnableDeltaRDS, true)

	makeEF := func(name, ns string, selector map[string]string, applyTo networking.EnvoyFilter_ApplyTo, ctx networking.EnvoyFilter_PatchContext) config.Config {
		spec := &networking.EnvoyFilter{
			ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
				{
					ApplyTo: applyTo,
					Match:   &networking.EnvoyFilter_EnvoyConfigObjectMatch{Context: ctx},
					Patch: &networking.EnvoyFilter_Patch{
						Operation: networking.EnvoyFilter_Patch_MERGE,
						Value:     &structpb.Struct{},
					},
				},
			},
		}
		if selector != nil {
			spec.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
		}
		return config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.EnvoyFilter,
				Name:             name,
				Namespace:        ns,
			},
			Spec: spec,
		}
	}

	// pushEnvoyFilters creates efs and builds the push through InitContext, as production pushes do,
	// so the request records the EnvoyFilter impacts.
	pushEnvoyFilters := func(t *testing.T, efs ...config.Config) *model.PushRequest {
		cg := core.NewConfigGenTest(t, core.TestOptions{})
		keys := sets.New[model.ConfigKey]()
		for _, ef := range efs {
			_, err := cg.Env().Create(ef)
			assert.NoError(t, err)
			keys.Insert(model.ConfigKey{Kind: kind.EnvoyFilter, Name: ef.Name, Namespace: ef.Namespace})
		}
		push := model.NewPushContext()
		req := &model.PushRequest{Push: push, ConfigsUpdated: keys}
		push.InitContext(cg.Env(), cg.PushContext(), req)
		return req
	}

	newGateway := func(push *model.PushContext) *model.Proxy {
		p := &model.Proxy{
			Type:            model.Router,
			ConfigNamespace: "istio-system",
			Labels:          map[string]string{"app": "ingressgateway"},
			Metadata:        &model.NodeMetadata{Namespace: "istio-system"},
		}
		p.SetSidecarScope(push)
		return p
	}

	newSidecar := func(push *model.PushContext) *model.Proxy {
		p := &model.Proxy{
			Type:            model.SidecarProxy,
			ConfigNamespace: "app",
			Labels:          map[string]string{"app": "backend"},
			Metadata:        &model.NodeMetadata{Namespace: "app"},
		}
		p.SetSidecarScope(push)
		return p
	}

	checkGenerators := func(t *testing.T, proxy *model.Proxy, req *model.PushRequest, wantProxy, wantCDS, wantLDS, wantRDS, wantEDS, wantECDS bool) {
		t.Helper()
		filtered, gotProxy := DefaultProxyNeedsPush(proxy, req)
		assert.Equal(t, gotProxy, wantProxy)
		if !wantProxy {
			return
		}
		_, gotCDS := cdsNeedsPush(filtered, proxy)
		gotLDS := ldsNeedsPush(proxy, filtered)
		_, gotRDS := rdsNeedsPush(filtered, proxy)
		gotEDS := edsNeedsPush(filtered, proxy)
		gotECDS := ecdsNeedsPush(filtered, proxy)
		assert.Equal(t, gotCDS, wantCDS)
		assert.Equal(t, gotLDS, wantLDS)
		assert.Equal(t, gotRDS, wantRDS)
		assert.Equal(t, gotEDS, wantEDS)
		assert.Equal(t, gotECDS, wantECDS)
	}

	t.Run("unrelated namespace skips all xDS", func(t *testing.T) {
		ef := makeEF("other-ef", "unrelated", nil, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		checkGenerators(t, gw, req, false, false, false, false, false, false)
	})

	t.Run("HTTP_FILTER EF pushes LDS only", func(t *testing.T) {
		ef := makeEF("lds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		checkGenerators(t, gw, req, true, false, true, false, false, false)
	})

	t.Run("CLUSTER EF pushes CDS and full EDS", func(t *testing.T) {
		ef := makeEF("cds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_CLUSTER, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		checkGenerators(t, gw, req, true, true, false, false, true, false)

		epKey := model.ConfigKey{Kind: kind.Endpoints, Name: "foo.example.com", Namespace: "default"}
		assert.Equal(t, canSendPartialFullPushes(req.CopyMerge(&model.PushRequest{ConfigsUpdated: sets.New(epKey)}), gw), false)
	})

	t.Run("HTTP_ROUTE EF pushes RDS only on gateway", func(t *testing.T) {
		ef := makeEF("rds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_HTTP_ROUTE, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		checkGenerators(t, gw, req, true, false, false, true, false, false)
	})

	t.Run("EXTENSION_CONFIG EF pushes ECDS only", func(t *testing.T) {
		ef := makeEF("ecds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_EXTENSION_CONFIG, networking.EnvoyFilter_ANY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		checkGenerators(t, gw, req, true, false, false, false, false, true)
	})

	t.Run("SIDECAR_INBOUND EF in root namespace pushes nothing on gateway, LDS only on sidecar", func(t *testing.T) {
		ef := makeEF("sidecar-ef", "istio-system", nil, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_SIDECAR_INBOUND)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		sc := newSidecar(req.Push)
		checkGenerators(t, gw, req, true, false, false, false, false, false)
		checkGenerators(t, sc, req, true, false, true, false, false, false)
	})

	t.Run("editing applyTo, deletion, and CopyMerge honor previous impact", func(t *testing.T) {
		key := model.ConfigKey{Kind: kind.EnvoyFilter, Name: "evolve-ef", Namespace: "istio-system"}
		dnsKey := model.ConfigKey{Kind: kind.DNSName, Name: "foo.example.com", Namespace: "istio-system"}

		cg := core.NewConfigGenTest(t, core.TestOptions{})
		_, err := cg.Env().Create(makeEF("evolve-ef", "istio-system", nil, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY))
		assert.NoError(t, err)
		push1 := model.NewPushContext()
		req1 := &model.PushRequest{Push: push1, ConfigsUpdated: sets.New(key)}
		push1.InitContext(cg.Env(), cg.PushContext(), req1)
		gw := newGateway(push1)
		checkGenerators(t, gw, req1, true, false, true, false, false, false)

		// Change applyTo from HTTP_FILTER to CLUSTER -> pushes LDS (remove), CDS (add), and EDS (warming).
		_, err = cg.Env().Update(makeEF("evolve-ef", "istio-system", nil, networking.EnvoyFilter_CLUSTER, networking.EnvoyFilter_GATEWAY))
		assert.NoError(t, err)
		push2 := model.NewPushContext()
		req2 := &model.PushRequest{Push: push2, ConfigsUpdated: sets.New(key)}
		push2.InitContext(cg.Env(), push1, req2)
		checkGenerators(t, gw, req2, true, true, true, false, true, false)

		// Delete EF -> pushes CDS (remove) and EDS (warming).
		assert.NoError(t, cg.Env().Delete(gvk.EnvoyFilter, "evolve-ef", "istio-system", nil))
		push3 := model.NewPushContext()
		req3 := &model.PushRequest{Push: push3, ConfigsUpdated: sets.New(key)}
		push3.InitContext(cg.Env(), push2, req3)
		checkGenerators(t, gw, req3, true, true, false, false, true, false)

		// Coalescing req3 (EF delete) with a subsequent non-EF push preserves the deleted EF's CDS impact.
		push4 := model.NewPushContext()
		req4 := &model.PushRequest{Push: push4, ConfigsUpdated: sets.New(dnsKey)}
		push4.InitContext(cg.Env(), push3, req4)
		merged := req3.CopyMerge(req4)
		checkGenerators(t, gw, merged, true, true, false, false, true, false)
	})

	t.Run("deletion observed during another EF's push is still pushed when its event arrives", func(t *testing.T) {
		keyA := model.ConfigKey{Kind: kind.EnvoyFilter, Name: "a", Namespace: "istio-system"}
		keyB := model.ConfigKey{Kind: kind.EnvoyFilter, Name: "b", Namespace: "istio-system"}
		cg := core.NewConfigGenTest(t, core.TestOptions{})
		for _, ef := range []config.Config{
			makeEF("a", "istio-system", nil, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY),
			makeEF("b", "istio-system", nil, networking.EnvoyFilter_CLUSTER, networking.EnvoyFilter_GATEWAY),
		} {
			_, err := cg.Env().Create(ef)
			assert.NoError(t, err)
		}
		push1 := model.NewPushContext()
		push1.InitContext(cg.Env(), cg.PushContext(), &model.PushRequest{Push: push1, ConfigsUpdated: sets.New(keyA, keyB)})
		gw := newGateway(push1)

		// B is deleted from the store, but only A's update event has been processed so far.
		assert.NoError(t, cg.Env().Delete(gvk.EnvoyFilter, "b", "istio-system", nil))
		_, err := cg.Env().Update(makeEF("a", "istio-system", nil, networking.EnvoyFilter_LISTENER, networking.EnvoyFilter_GATEWAY))
		assert.NoError(t, err)
		push2 := model.NewPushContext()
		req2 := &model.PushRequest{Push: push2, ConfigsUpdated: sets.New(keyA)}
		push2.InitContext(cg.Env(), push1, req2)
		checkGenerators(t, gw, req2, true, false, true, false, false, false)
		gw.SetSidecarScope(push2)
		assert.Equal(t, len(push2.EnvoyFilters(gw).Patches[networking.EnvoyFilter_CLUSTER]), 1)

		// B's deletion event removes its cluster patch with CDS and EDS pushes.
		push3 := model.NewPushContext()
		req3 := &model.PushRequest{Push: push3, ConfigsUpdated: sets.New(keyB)}
		push3.InitContext(cg.Env(), push2, req3)
		checkGenerators(t, gw, req3, true, true, false, false, true, false)
		gw.SetSidecarScope(push3)
		assert.Equal(t, len(push3.EnvoyFilters(gw).Patches[networking.EnvoyFilter_CLUSTER]), 0)
	})

	t.Run("coalesced HTTP_FILTER EF preserves delta CDS, RDS, and partial EDS", func(t *testing.T) {
		ef := makeEF("lds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)

		seKey := model.ConfigKey{Kind: kind.ServiceEntry, Name: "foo.example.com", Namespace: "default"}
		vsKey := model.ConfigKey{Kind: kind.VirtualService, Name: "foo", Namespace: "default"}

		cdsReq, needsCDS := cdsNeedsPush(req.CopyMerge(&model.PushRequest{ConfigsUpdated: sets.New(seKey)}), gw)
		assert.Equal(t, needsCDS, true)
		assert.Equal(t, cdsReq.ConfigsUpdated, sets.New(seKey))

		rdsReq, needsRDS := rdsNeedsPush(req.CopyMerge(&model.PushRequest{ConfigsUpdated: sets.New(vsKey)}), gw)
		assert.Equal(t, needsRDS, true)
		assert.Equal(t, rdsReq.ConfigsUpdated, sets.New(vsKey))

		epKey := model.ConfigKey{Kind: kind.Endpoints, Name: "foo.example.com", Namespace: "default"}
		edsReq := req.CopyMerge(&model.PushRequest{ConfigsUpdated: sets.New(epKey)})
		assert.Equal(t, edsNeedsPush(edsReq, gw), true)
		assert.Equal(t, canSendPartialFullPushes(edsReq, gw), true)
	})

	t.Run("coalesced headless marker and EXTENSION_CONFIG EF only pushes ECDS", func(t *testing.T) {
		ef := makeEF("ecds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_EXTENSION_CONFIG, networking.EnvoyFilter_ANY)
		efReq := pushEnvoyFilters(t, ef)
		gw := newGateway(efReq.Push)
		headless := &model.PushRequest{
			ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "headless.default.svc.cluster.local", Namespace: "default"}),
			Reason:         model.NewReasonStats(model.HeadlessEndpointUpdate),
		}
		req := efReq.CopyMerge(headless)

		_, gotCDS := cdsNeedsPush(req, gw)
		_, gotRDS := rdsNeedsPush(req, gw)
		assert.Equal(t, gotCDS, false)
		assert.Equal(t, ldsNeedsPush(gw, req), false)
		assert.Equal(t, gotRDS, false)
		assert.Equal(t, ecdsNeedsPush(req, gw), true)
	})

	t.Run("non-ECDS EF coalesced with unrelated Secret does not force ECDS push", func(t *testing.T) {
		ef := makeEF("lds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY)
		req := pushEnvoyFilters(t, ef)
		gw := newGateway(req.Push)
		secretKey := model.ConfigKey{Kind: kind.Secret, Name: "unrelated", Namespace: "istio-system"}
		merged := req.CopyMerge(&model.PushRequest{ConfigsUpdated: sets.New(secretKey)})
		assert.Equal(t, onlyReferencedConfigsUpdated(merged, gw), true)
	})

	t.Run("EF without recorded impact pushes all affected types", func(t *testing.T) {
		ef := makeEF("lds-ef", "istio-system", map[string]string{"app": "ingressgateway"}, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_GATEWAY)
		push := pushEnvoyFilters(t, ef).Push
		gw := newGateway(push)
		req := &model.PushRequest{
			Push:           push,
			ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.EnvoyFilter, Name: "lds-ef", Namespace: "istio-system"}),
		}
		checkGenerators(t, gw, req, true, true, true, true, true, true)
	})
}
