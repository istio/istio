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

package ambient

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"istio.io/api/annotation"
	"istio.io/api/security/v1beta1"
	securityclient "istio.io/client-go/pkg/apis/security/v1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/security/trustdomain"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi/security"
)

const (
	staticStrictPolicyName = "istio_converted_static_strict" // use '_' character since those are illegal in k8s names
)

func (a *index) Policies(requested sets.Set[model.ConfigKey]) []model.WorkloadAuthorization {
	// TODO: use many Gets instead of List?
	cfgs := a.authorizationPolicies.List()
	l := len(cfgs)
	if len(requested) > 0 {
		l = len(requested)
	}
	res := make([]model.WorkloadAuthorization, 0, l)
	for _, cfg := range cfgs {
		// a nil Authorization means the WorkloadAuthorization contains an error condition which needs to be written but
		// is otherwise an invalid policy and will be ignored
		if cfg.Authorization == nil {
			continue
		}
		k := model.ConfigKey{
			Kind:      kind.AuthorizationPolicy,
			Name:      cfg.Authorization.Name,
			Namespace: cfg.Authorization.Namespace,
		}

		if len(requested) > 0 && !requested.Contains(k) {
			continue
		}
		res = append(res, cfg)
	}
	return res
}

func getOldestPeerAuthn(policies []*securityclient.PeerAuthentication) *securityclient.PeerAuthentication {
	var oldest *securityclient.PeerAuthentication
	for _, pol := range policies {
		if oldest == nil || pol.CreationTimestamp.Before(&oldest.CreationTimestamp) {
			oldest = pol
		}
	}
	return oldest
}

// convertedSelectorPeerAuthentications returns a list of keys corresponding to one or both of:
// [static STRICT policy, port-level (potentially merged) STRICT policy] based on the effective PeerAuthentication policy
func convertedSelectorPeerAuthentications(rootNamespace string, configs []*securityclient.PeerAuthentication) []string {
	var meshCfg, namespaceCfg, workloadCfg *securityclient.PeerAuthentication
	for _, cfg := range configs {
		spec := &cfg.Spec
		if spec.Selector == nil || len(spec.Selector.MatchLabels) == 0 {
			// Namespace-level or mesh-level policy
			if cfg.Namespace == rootNamespace {
				if meshCfg == nil || cfg.CreationTimestamp.Before(&meshCfg.CreationTimestamp) {
					log.Debugf("Switch selected mesh policy to %s.%s (%v)", cfg.Name, cfg.Namespace, cfg.CreationTimestamp)
					meshCfg = cfg
				}
			} else {
				if namespaceCfg == nil || cfg.CreationTimestamp.Before(&namespaceCfg.CreationTimestamp) {
					log.Debugf("Switch selected namespace policy to %s.%s (%v)", cfg.Name, cfg.Namespace, cfg.CreationTimestamp)
					namespaceCfg = cfg
				}
			}
		} else if cfg.Namespace != rootNamespace {
			if workloadCfg == nil || cfg.CreationTimestamp.Before(&workloadCfg.CreationTimestamp) {
				log.Debugf("Switch selected workload policy to %s.%s (%v)", cfg.Name, cfg.Namespace, cfg.CreationTimestamp)
				workloadCfg = cfg
			}
		}
	}

	// Whether it comes from a mesh-wide, namespace-wide, or workload-specific policy
	// if the effective policy is STRICT, then reference our static STRICT policy
	var isEffectiveStrictPolicy bool
	// Only 1 per port workload policy can be effective at a time. In the case of a conflict
	// the oldest policy wins.
	var effectivePortLevelPolicyKey string

	// Process in mesh, namespace, workload order to resolve inheritance (UNSET)
	if meshCfg != nil {
		isEffectiveStrictPolicy = isMtlsModeStrict(meshCfg.Spec.Mtls)
	}

	if namespaceCfg != nil {
		if !isMtlsModeUnset(namespaceCfg.Spec.Mtls) {
			isEffectiveStrictPolicy = isMtlsModeStrict(namespaceCfg.Spec.Mtls)
		}
	}

	if workloadCfg == nil {
		return effectivePeerAuthenticationKeys(rootNamespace, isEffectiveStrictPolicy, "")
	}

	workloadSpec := &workloadCfg.Spec

	if isMtlsModeStrict(workloadSpec.Mtls) {
		isEffectiveStrictPolicy = true
	}

	if isMtlsModePermissive(workloadSpec.Mtls) || isMtlsModeDisable(workloadSpec.Mtls) {
		isEffectiveStrictPolicy = false
	}

	if workloadSpec.PortLevelMtls != nil {
		switch workloadSpec.GetMtls().GetMode() {
		case v1beta1.PeerAuthentication_MutualTLS_STRICT:
			foundPermissive := false
			for _, portMtls := range workloadSpec.PortLevelMtls {
				if isMtlsModePermissive(portMtls) || isMtlsModeDisable(portMtls) {
					foundPermissive = true
					break
				}
			}

			if foundPermissive {
				// If we found a non-strict policy, we need to reference this workload policy to see the port level exceptions
				effectivePortLevelPolicyKey = workloadCfg.Namespace + "/" + model.GetAmbientPolicyConfigName(model.ConfigKey{
					Name:      workloadCfg.Name,
					Kind:      kind.PeerAuthentication,
					Namespace: workloadCfg.Namespace,
				})
				isEffectiveStrictPolicy = false // don't send our static STRICT policy since the converted form of this policy will include the default STRICT mode
			}
		case v1beta1.PeerAuthentication_MutualTLS_PERMISSIVE, v1beta1.PeerAuthentication_MutualTLS_DISABLE:
			foundStrict := false
			for _, portMtls := range workloadSpec.PortLevelMtls {
				if isMtlsModeStrict(portMtls) {
					foundStrict = true
					break
				}
			}

			// There's a STRICT port mode, so we need to reference this policy in the workload
			if foundStrict {
				effectivePortLevelPolicyKey = workloadCfg.Namespace + "/" + model.GetAmbientPolicyConfigName(model.ConfigKey{
					Name:      workloadCfg.Name,
					Kind:      kind.PeerAuthentication,
					Namespace: workloadCfg.Namespace,
				})
			}
		default: // Unset
			if isEffectiveStrictPolicy {
				// Strict mesh or namespace policy
				foundPermissive := false
				for _, portMtls := range workloadSpec.PortLevelMtls {
					if isMtlsModePermissive(portMtls) || isMtlsModeDisable(portMtls) {
						foundPermissive = true
						break
					}
				}

				if foundPermissive {
					// If we found a non-strict policy, we need to reference this workload policy to see the port level exceptions
					effectivePortLevelPolicyKey = workloadCfg.Namespace + "/" + model.GetAmbientPolicyConfigName(model.ConfigKey{
						Name:      workloadCfg.Name,
						Kind:      kind.PeerAuthentication,
						Namespace: workloadCfg.Namespace,
					})
					// We DON'T want to send the static STRICT policy since the merged form of this policy will include the default STRICT mode
					isEffectiveStrictPolicy = false
				}
			} else {
				// Permissive mesh or namespace policy
				isEffectiveStrictPolicy = false // any ports that aren't specified will be PERMISSIVE so this workload isn't effectively under a STRICT policy
				foundStrict := false
				for _, portMtls := range workloadSpec.PortLevelMtls {
					if isMtlsModeStrict(portMtls) {
						foundStrict = true
						continue
					}
				}

				// There's a STRICT port mode, so we need to reference this policy in the workload
				if foundStrict {
					effectivePortLevelPolicyKey = workloadCfg.Namespace + "/" + model.GetAmbientPolicyConfigName(model.ConfigKey{
						Name:      workloadCfg.Name,
						Kind:      kind.PeerAuthentication,
						Namespace: workloadCfg.Namespace,
					})
				}
			}
		}
	}

	return effectivePeerAuthenticationKeys(rootNamespace, isEffectiveStrictPolicy, effectivePortLevelPolicyKey)
}

func effectivePeerAuthenticationKeys(rootNamespace string, isEffectiveStringPolicy bool, effectiveWorkloadPolicyKey string) []string {
	res := sets.New[string]()

	if isEffectiveStringPolicy {
		res.Insert(fmt.Sprintf("%s/%s", rootNamespace, staticStrictPolicyName))
	}

	if effectiveWorkloadPolicyKey != "" {
		res.Insert(effectiveWorkloadPolicyKey)
	}

	return sets.SortedList(res)
}

// convertPeerAuthentication converts a PeerAuthentication to an L4 authorization policy (i.e. security.Authorization)
// taking into account the top level policies (and merging if necessary)
func convertPeerAuthentication(rootNamespace string, cfg, nsCfg, rootCfg *securityclient.PeerAuthentication) *security.Authorization {
	pa := &cfg.Spec

	mode := pa.GetMtls().GetMode()

	scope := security.Scope_WORKLOAD_SELECTOR
	// violates case #1, #2, or #3
	if cfg.Namespace == rootNamespace || pa.Selector == nil || len(pa.Selector.MatchLabels) == 0 || len(pa.PortLevelMtls) == 0 {
		log.Debugf("skipping PeerAuthentication %s/%s for ambient since it isn't a workload policy with port level mTLS", cfg.Namespace, cfg.Name)
		return nil
	}

	action := security.Action_DENY
	var rules []*security.Rules
	var groups []*security.Group

	if mode == v1beta1.PeerAuthentication_MutualTLS_STRICT {
		rules = append(rules, &security.Rules{
			Matches: []*security.Match{
				{
					NotPrincipals: []*security.StringMatch{
						{
							MatchType: &security.StringMatch_Presence{},
						},
					},
				},
			},
		})
	}

	// If we have a strict policy and all of the ports are strict, it's effectively a strict policy
	// so we can exit early and have the WorkloadRbac xDS server push its static strict policy.
	// Note that this doesn't actually attach the policy to any workload; it just makes it available
	// to ztunnel in case a workload needs it.
	foundNonStrictPortmTLS := false
	for port, mtls := range maps.SeqStable(pa.PortLevelMtls) {
		switch portMtlsMode := mtls.GetMode(); {
		case portMtlsMode == v1beta1.PeerAuthentication_MutualTLS_STRICT:
			// If either:
			// 1. The workload-level policy is STRICT
			// 2. The workload level policy is nil/unset and the namespace-level policy is STRICT
			// 3. The workload level policy is nil/unset and the namespace-level policy is nil/unset and the mesh-level policy is STRICT
			// then we don't need to add a rule for this STRICT port since it will be enforced by the parent policy
			if isMtlsModeStrict(pa.GetMtls()) || // #1
				(isMtlsModeUnset(pa.GetMtls()) && // First condition for #2 and #3
					((nsCfg != nil && isMtlsModeStrict(nsCfg.Spec.Mtls)) || // #2
						// #3
						((nsCfg == nil || isMtlsModeUnset(nsCfg.Spec.Mtls)) && rootCfg != nil && isMtlsModeStrict(rootCfg.Spec.Mtls)))) {
				log.Debugf("skipping port %d/%s for PeerAuthentication %s/%s for ambient since the parent mTLS mode is %s",
					port, portMtlsMode, cfg.Namespace, cfg.Name, mode)
				continue
			}
			// Groups are OR'd so we need to create one for each STRICT workload port
			groups = append(groups, &security.Group{
				Rules: []*security.Rules{
					{
						Matches: []*security.Match{
							{
								NotPrincipals: []*security.StringMatch{
									{
										MatchType: &security.StringMatch_Presence{},
									},
								},
								DestinationPorts: []uint32{port},
							},
						},
					},
				},
			})
		case portMtlsMode == v1beta1.PeerAuthentication_MutualTLS_PERMISSIVE, portMtlsMode == v1beta1.PeerAuthentication_MutualTLS_DISABLE:
			// Check top-level mode
			if mode == v1beta1.PeerAuthentication_MutualTLS_PERMISSIVE || mode == v1beta1.PeerAuthentication_MutualTLS_DISABLE {
				// we don't care; log and continue
				log.Debugf("skipping port %d/%s for PeerAuthentication %s/%s for ambient since the parent mTLS mode is %s",
					port, portMtlsMode, cfg.Namespace, cfg.Name, mode)
				continue
			}

			// An UNSET namespace policy inherits the mesh-wide mode, same resolution as the STRICT case above
			if mode == v1beta1.PeerAuthentication_MutualTLS_UNSET &&
				!((nsCfg != nil && isMtlsModeStrict(nsCfg.Spec.Mtls)) ||
					((nsCfg == nil || isMtlsModeUnset(nsCfg.Spec.Mtls)) && rootCfg != nil && isMtlsModeStrict(rootCfg.Spec.Mtls))) {
				// we don't care; log and continue
				log.Debugf("skipping port %d/%s for PeerAuthentication %s/%s for ambient since it's not STRICT and the effective policy is not STRICT",
					port, portMtlsMode, cfg.Namespace, cfg.Name)
				continue
			}

			foundNonStrictPortmTLS = true

			// If the top level policy is STRICT, we need to add a rule for the port that exempts it from the deny policy
			rules = append(rules, &security.Rules{
				Matches: []*security.Match{
					{
						NotDestinationPorts: []uint32{port}, // if the incoming connection does not match this port, deny (notice there's no principals requirement)
					},
				},
			})
		default:
			log.Debugf("skipping port %d for PeerAuthentication %s/%s for ambient since it is %s", port, cfg.Namespace, cfg.Name, portMtlsMode)
			continue
		}
	}

	// If the top level TLS mode is STRICT and all of the port level mTLS modes are STRICT, this is just a strict policy and we'll exit early
	if mode == v1beta1.PeerAuthentication_MutualTLS_STRICT && !foundNonStrictPortmTLS {
		return nil
	}

	if len(rules) == 0 && len(groups) == 0 {
		// we never added any rules or groups; return
		return nil
	}

	// We only need to merge if the effective policy is STRICT, the workload policy's mode is unstrict, and we have a non-strict port level policy
	var shouldMergeStrict bool
	// Merge if there's a STRICT root policy and the namespace policy is nil, UNSET or STRICT
	if rootCfg != nil && isMtlsModeStrict(rootCfg.Spec.Mtls) && (nsCfg == nil || isMtlsModeUnset(nsCfg.Spec.Mtls) || isMtlsModeStrict(nsCfg.Spec.Mtls)) {
		shouldMergeStrict = true
	} else if nsCfg != nil && isMtlsModeStrict(nsCfg.Spec.Mtls) { // Merge if there's a STRICT namespace policy
		shouldMergeStrict = true
	}

	// If the effective policy (namespace or mesh) is STRICT and we have a non-strict port level policy,
	// we need to merge that strictness into the workload policy so that the static strict policy can be elided
	// from the workload's policy list.
	if shouldMergeStrict && foundNonStrictPortmTLS {
		rules = append(rules, &security.Rules{
			Matches: []*security.Match{
				{
					NotPrincipals: []*security.StringMatch{
						{
							MatchType: &security.StringMatch_Presence{},
						},
					},
				},
			},
		})
	}

	if len(rules) > 0 {
		groups = append(groups, &security.Group{
			Rules: rules,
		})
	}

	opol := &security.Authorization{
		Name: model.GetAmbientPolicyConfigName(model.ConfigKey{
			Name:      cfg.Name,
			Kind:      kind.PeerAuthentication,
			Namespace: cfg.Namespace,
		}),
		Namespace: cfg.Namespace,
		Scope:     scope,
		Action:    action,
		Groups:    groups,
	}

	return opol
}

func convertAuthorizationPolicy(
	rootns string,
	tdBundle trustdomain.Bundle,
	obj *securityclient.AuthorizationPolicy,
) (*security.Authorization, *model.StatusMessage) {
	pol := &obj.Spec

	var dryRun bool
	if val := obj.Annotations[annotation.IoIstioDryRun.Name]; val != "" {
		var convErr error
		if dryRun, convErr = strconv.ParseBool(val); convErr != nil {
			// proceed anyway?
			log.Errorf("Unable to parse dry run annotation, encountered error %v", convErr)
		}
	}

	if dryRun && !features.EnableWdsDryRunAuthzPol {
		msg := fmt.Sprintf("found policy \"%s/%s\" using dry-run annotation, but support for ambient dry-run authorizationPolicies isn't enabled",
			obj.Namespace, obj.Name)
		log.Debug(msg)
		return nil, &model.StatusMessage{
			Reason:  "UnsupportedValue",
			Message: msg,
		}
	}

	polTargetRef := model.GetTargetRefs(pol)
	if len(polTargetRef) > 0 {
		// TargetRef is not intended for ztunnel
		return nil, nil
	}

	scope := security.Scope_WORKLOAD_SELECTOR
	if pol.GetSelector() == nil || len(pol.GetSelector().GetMatchLabels()) == 0 {
		scope = security.Scope_NAMESPACE
		// TODO: TDA
		if rootns == obj.Namespace {
			scope = security.Scope_GLOBAL // TODO: global workload?
		}
	}
	action := security.Action_ALLOW
	switch pol.Action {
	case v1beta1.AuthorizationPolicy_ALLOW:
	case v1beta1.AuthorizationPolicy_DENY:
		action = security.Action_DENY
	default:
		return nil, &model.StatusMessage{
			Reason:  "UnsupportedValue",
			Message: fmt.Sprintf("ztunnel does not support the %s action", pol.Action),
		}
	}
	opol := &security.Authorization{
		Name:      obj.Name,
		Namespace: obj.Namespace,
		Scope:     scope,
		Action:    action,
		Groups:    nil,
		DryRun:    dryRun,
	}

	rulesWithL7 := sets.New[string]()
	unsupportedTrustDomains := sets.New[string]()

	for _, rule := range pol.Rules {
		if rule == nil {
			continue
		}
		rules, foundL7, foundTrustDomains := handleRule(action, rule, obj.Namespace, tdBundle)
		if rules != nil {
			rg := &security.Group{
				Rules: rules,
			}
			opol.Groups = append(opol.Groups, rg)
		}
		rulesWithL7.InsertAll(foundL7...)
		unsupportedTrustDomains.InsertAll(foundTrustDomains...)
	}
	// these are accepted with warning conditions
	var messages []string
	if len(rulesWithL7) > 0 {
		var boilerplate string
		switch {
		case action == security.Action_DENY && !hasEffectiveRules(opol.Groups):
			// After omitting L7 fields, no group can match (empty matches are
			// skipped by ztunnel), so the DENY is a no-op.
			boilerplate = httpDenyNoEffectBoilerplate
		case action == security.Action_DENY:
			boilerplate = httpDenyMixedBoilerplate
		default:
			boilerplate = httpAllowRuleBoilerplate
		}

		warnings := slices.Join(", ", sets.SortedList(rulesWithL7)...)
		messages = append(messages, fmt.Sprintf(httpRuleFmt, warnings, boilerplate))
	}
	if len(unsupportedTrustDomains) > 0 {
		boilerplate := trustDomainAllowBoilerplate
		if action == security.Action_DENY {
			boilerplate = trustDomainDenyBoilerplate
			// A group without clauses matches every connection at ztunnel.
			if slices.FindFunc(opol.Groups, func(g *security.Group) bool { return len(g.Rules) == 0 }) != nil {
				boilerplate += " " + trustDomainDenyAllBoilerplate
			}
		}
		fields := slices.Join(", ", sets.SortedList(unsupportedTrustDomains)...)
		messages = append(messages, fmt.Sprintf(trustDomainFmt, fields, boilerplate))
	}
	if len(messages) > 0 {
		return opol, &model.StatusMessage{
			Reason:  "UnsupportedValue",
			Message: strings.Join(messages, " "),
		}
	}

	return opol, nil
}

const (
	httpRuleFmt string = "ztunnel does not support HTTP attributes (found: %s). " +
		"In ambient mode you must use a waypoint proxy to enforce HTTP rules. %s"

	httpDenyNoEffectBoilerplate string = "After omitting unsupported HTTP attributes, this DENY policy has no enforceable rules at ztunnel " +
		"and will have no effect. Deploy a waypoint proxy and use a targetRef to enforce this policy."
	httpDenyMixedBoilerplate string = "DENY policy with HTTP attributes is enforced without the HTTP rules. " +
		"This will be more restrictive than requested."
	httpAllowRuleBoilerplate string = "Within an ALLOW policy, rules matching HTTP attributes are omitted. " +
		"This will be more restrictive than requested."

	trustDomainFmt string = "ztunnel cannot enforce some trust domain restrictions as written (fields: %s). " +
		"It supports only \"*\" or a single trailing wildcard in a trust domain, and cannot combine principals and " +
		"trustDomains in one source. %s"

	trustDomainAllowBoilerplate string = "Within an ALLOW policy, rules with these restrictions are omitted. " +
		"This will be more restrictive than requested."
	trustDomainDenyBoilerplate string = "Within a DENY policy, an unenforceable trustDomains field or values list " +
		"is replaced by requiring any peer identity (trustDomains next to principals is dropped), and unsupported " +
		"notTrustDomains and notValues entries are dropped."
	trustDomainDenyAllBoilerplate string = "This DENY policy now matches all traffic in its scope, including plaintext traffic."
)

func httpOperations(op *v1beta1.Operation) []string {
	foundUnsupportedOperations := []string{}
	if len(op.GetHosts()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "hosts")
	}
	if len(op.GetNotHosts()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "notHosts")
	}
	if len(op.GetMethods()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "methods")
	}
	if len(op.GetNotMethods()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "notMethods")
	}
	if len(op.GetPaths()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "paths")
	}
	if len(op.GetNotPaths()) > 0 {
		foundUnsupportedOperations = append(foundUnsupportedOperations, "notPaths")
	}
	return foundUnsupportedOperations
}

func httpSources(s *v1beta1.Source) []string {
	foundUnsupportedSources := []string{}

	if len(s.GetRemoteIpBlocks()) > 0 {
		foundUnsupportedSources = append(foundUnsupportedSources, "remoteIpBlocks")
	}
	if len(s.GetNotRemoteIpBlocks()) > 0 {
		foundUnsupportedSources = append(foundUnsupportedSources, "notRemoteIpBlocks")
	}
	if len(s.GetRequestPrincipals()) > 0 {
		foundUnsupportedSources = append(foundUnsupportedSources, "requestPrincipals")
	}
	if len(s.GetNotRequestPrincipals()) > 0 {
		foundUnsupportedSources = append(foundUnsupportedSources, "notRequestPrincipals")
	}

	return foundUnsupportedSources
}

// isMatchEmpty reports whether a Match has no fields populated.
// An empty match sent to ztunnel is skipped (match-none), not match-all.
func isMatchEmpty(m *security.Match) bool {
	return m == nil || protoconv.Equals(m, &security.Match{})
}

// hasEffectiveRules reports whether the policy has at least one group that will
// fire at ztunnel. Groups with only empty matches are skipped by ztunnel and
// will never trigger.
func hasEffectiveRules(groups []*security.Group) bool {
	for _, g := range groups {
		if g == nil {
			continue
		}
		// Empty Authz rule → Group with no clauses → match-all at ztunnel.
		if len(g.Rules) == 0 {
			return true
		}
		groupEffective := true
		for _, clause := range g.Rules {
			hasNonEmpty := false
			for _, m := range clause.GetMatches() {
				if !isMatchEmpty(m) {
					hasNonEmpty = true
					break
				}
			}
			if !hasNonEmpty {
				groupEffective = false
				break
			}
		}
		if groupEffective {
			return true
		}
	}
	return false
}

// handleRule converts a rule, and returns the HTTP attributes and the trust domain fields it cannot enforce.
func handleRule(
	action security.Action,
	rule *v1beta1.Rule,
	ruleNamespace string,
	tdBundle trustdomain.Bundle,
) ([]*security.Rules, []string, []string) {
	l7RuleFound := false
	httpMatch := sets.New[string]()
	unsupportedTrustDomains := sets.New[string]()
	toMatches := []*security.Match{}
	for _, to := range rule.To {
		op := to.GetOperation()
		problems := httpOperations(op)
		if len(problems) > 0 {
			l7RuleFound = true
			httpMatch.InsertAll(problems...)
		}
		match := &security.Match{
			DestinationPorts:    stringToPort(op.GetPorts()),
			NotDestinationPorts: stringToPort(op.GetNotPorts()),
		}
		toMatches = append(toMatches, match)
	}
	fromMatches := []*security.Match{}
	anySource := false
	for _, from := range rule.From {
		op := from.GetSource()
		problems := httpSources(op)
		if len(problems) > 0 {
			l7RuleFound = true
			httpMatch.InsertAll(problems...)
		}
		match := &security.Match{
			SourceIps:          stringToIP(op.GetIpBlocks()),
			NotSourceIps:       stringToIP(op.GetNotIpBlocks()),
			Namespaces:         stringToMatch(op.GetNamespaces()),
			NotNamespaces:      stringToMatch(op.GetNotNamespaces()),
			ServiceAccounts:    stringToServiceAccountMatch(op.GetServiceAccounts(), ruleNamespace),
			NotServiceAccounts: stringToServiceAccountMatch(op.GetNotServiceAccounts(), ruleNamespace),
			Principals:         stringToMatch(tdBundle.ReplaceTrustDomainAliases(op.GetPrincipals())),
			NotPrincipals:      stringToMatch(tdBundle.ReplaceTrustDomainAliases(op.GetNotPrincipals())),
		}
		if unsupported := applyTrustDomains(match, op, tdBundle); len(unsupported) > 0 {
			unsupportedTrustDomains.InsertAll(unsupported...)
			// ztunnel skips an empty match, which would disable a DENY. Without any constraint left,
			// as can happen when only negated values are dropped, the source matches every peer.
			anySource = anySource || isMatchEmpty(match)
		}
		fromMatches = append(fromMatches, match)
	}

	rules := []*security.Rules{}
	if len(toMatches) > 0 {
		rules = append(rules, &security.Rules{Matches: toMatches})
	}
	// Sources are OR-ed, so if one of them matches every peer there is no source restriction.
	if len(fromMatches) > 0 && !anySource {
		rules = append(rules, &security.Rules{Matches: fromMatches})
	}
	for _, when := range rule.When {
		if when == nil {
			continue
		}
		l4 := l4WhenAttributes.Contains(when.Key)
		if !l4 {
			l7RuleFound = true
			httpMatch.Insert(when.Key)
		}
		positiveMatch := &security.Match{
			Namespaces:       whenMatch("source.namespace", when, false, stringToMatch),
			Principals:       whenMatch("source.principal", when, false, aliasedPrincipals(tdBundle)),
			SourceIps:        whenMatch("source.ip", when, false, stringToIP),
			DestinationPorts: whenMatch("destination.port", when, false, stringToPort),
			DestinationIps:   whenMatch("destination.ip", when, false, stringToIP),

			NotNamespaces:       whenMatch("source.namespace", when, true, stringToMatch),
			NotPrincipals:       whenMatch("source.principal", when, true, aliasedPrincipals(tdBundle)),
			NotSourceIps:        whenMatch("source.ip", when, true, stringToIP),
			NotDestinationPorts: whenMatch("destination.port", when, true, stringToPort),
			NotDestinationIps:   whenMatch("destination.ip", when, true, stringToIP),
		}
		if when.Key == "source.trustDomain" {
			pos, okPos := positiveTrustDomainMatches(tdBundle.ExpandTrustDomainAliases(when.Values))
			neg, okNeg := trustDomainsToPrincipalMatches(tdBundle.ExpandTrustDomainAliases(when.NotValues))
			// Expressible negated values can be kept, as that does not narrow a DENY.
			positiveMatch.Principals, positiveMatch.NotPrincipals = pos, neg
			if !okPos || !okNeg {
				unsupportedTrustDomains.Insert(when.Key)
				// ztunnel skips an empty match, which would disable a DENY.
				if isMatchEmpty(positiveMatch) {
					continue
				}
			}
		}
		rules = append(rules, &security.Rules{Matches: []*security.Match{positiveMatch}})
	}
	if action == security.Action_ALLOW && (l7RuleFound || len(unsupportedTrustDomains) > 0) {
		// L7 policies, and unsupported trust domain restrictions, never match for ALLOW
		// For DENY, empty matches from L7 attributes are still emitted; ztunnel skips them (no-op).
		rules = nil
	}
	// we will sort later, don't spend effort sorting now
	return rules, httpMatch.UnsortedList(), unsupportedTrustDomains.UnsortedList()
}

var l4WhenAttributes = sets.New(
	"source.ip",
	"source.namespace",
	"source.principal",
	"source.trustDomain",
	"destination.ip",
	"destination.port",
)

// applyTrustDomains converts trust domain constraints to principal matches. It reports
// constraints that cannot be enforced, so callers can omit ALLOW rules and avoid broadening DENY rules.
func applyTrustDomains(m *security.Match, s *v1beta1.Source, tdBundle trustdomain.Bundle) []string {
	var unsupported []string
	if tds := s.GetTrustDomains(); len(tds) > 0 {
		pm, ok := positiveTrustDomainMatches(tdBundle.ExpandTrustDomainAliases(tds))
		// Principal values are OR-ed, so the trust domain can only be expressed when no principals are set,
		// or by keeping the exact principals that belong to one of the trust domains.
		switch {
		case len(m.Principals) == 0:
			m.Principals = pm
		case ok:
			if kept, intersected := intersectPrincipals(m.Principals, pm); intersected {
				m.Principals = kept
				break
			}
			ok = false
		}
		if !ok {
			unsupported = append(unsupported, "trustDomains")
		}
	}
	if ntds := s.GetNotTrustDomains(); len(ntds) > 0 {
		pm, ok := trustDomainsToPrincipalMatches(tdBundle.ExpandTrustDomainAliases(ntds))
		// NOT(any notPrincipals) AND NOT(any notTrustDomains) == NOT(any of the union).
		m.NotPrincipals = append(m.NotPrincipals, pm...)
		if !ok {
			unsupported = append(unsupported, "notTrustDomains")
		}
	}
	return unsupported
}

// intersectPrincipals keeps the exact principals whose trust domain matches one of the trust domain matches.
// It returns false if the intersection cannot be expressed: a non-exact principal, or no principal left.
func intersectPrincipals(principals, tdMatches []*security.StringMatch) ([]*security.StringMatch, bool) {
	var kept []*security.StringMatch
	for _, p := range principals {
		exact, isExact := p.GetMatchType().(*security.StringMatch_Exact)
		if !isExact {
			return nil, false
		}
		// Trust domain matches are presence or a prefix, which hold for the principal if they hold for its trust domain.
		for _, tm := range tdMatches {
			var matches bool
			switch t := tm.GetMatchType().(type) {
			case *security.StringMatch_Presence:
				matches = true
			case *security.StringMatch_Prefix:
				matches = strings.HasPrefix(exact.Exact, t.Prefix)
			}
			if matches {
				kept = append(kept, p)
				break
			}
		}
	}
	return kept, len(kept) > 0
}

// positiveTrustDomainMatches converts trust domain values of which one must match. If any of them cannot
// be expressed, it returns false and a match for any identity: a superset of the values, which unlike
// dropping them does not match plaintext peers.
func positiveTrustDomainMatches(tds []string) ([]*security.StringMatch, bool) {
	res, ok := trustDomainsToPrincipalMatches(tds)
	if !ok {
		return []*security.StringMatch{{MatchType: &security.StringMatch_Presence{}}}, false
	}
	return res, true
}

// trustDomainsToPrincipalMatches converts trust domain values into principal matches.
// Values that cannot be expressed as a single principal match are skipped, and false is returned.
func trustDomainsToPrincipalMatches(tds []string) ([]*security.StringMatch, bool) {
	res := make([]*security.StringMatch, 0, len(tds))
	ok := true
	for _, td := range tds {
		var sm *security.StringMatch
		switch {
		case td == "*":
			sm = &security.StringMatch{MatchType: &security.StringMatch_Presence{}}
		case strings.Contains(strings.TrimSuffix(td, "*"), "*"):
			// Any other wildcard would require matching the middle of the principal.
			ok = false
			continue
		case strings.HasSuffix(td, "*"):
			if strings.Contains(td, "/") {
				// A principal prefix cannot preserve the wildcard's component boundary.
				ok = false
				continue
			}
			sm = &security.StringMatch{MatchType: &security.StringMatch_Prefix{Prefix: strings.TrimSuffix(td, "*")}}
		default:
			sm = &security.StringMatch{MatchType: &security.StringMatch_Prefix{Prefix: td + "/"}}
		}
		res = append(res, sm)
	}
	return res, ok
}

func whenMatch[T any](s string, when *v1beta1.Condition, invert bool, f func(v []string) []T) []T {
	if when.Key != s {
		return nil
	}
	if invert {
		return f(when.NotValues)
	}
	return f(when.Values)
}

// aliasedPrincipals expands principals with the trust domain aliases, like sidecars do.
func aliasedPrincipals(tdBundle trustdomain.Bundle) func([]string) []*security.StringMatch {
	return func(v []string) []*security.StringMatch {
		return stringToMatch(tdBundle.ReplaceTrustDomainAliases(v))
	}
}

func stringToMatch(rules []string) []*security.StringMatch {
	res := make([]*security.StringMatch, 0, len(rules))
	for _, v := range rules {
		var sm *security.StringMatch
		switch {
		case v == "*":
			sm = &security.StringMatch{MatchType: &security.StringMatch_Presence{}}
		case strings.HasPrefix(v, "*"):
			sm = &security.StringMatch{MatchType: &security.StringMatch_Suffix{
				Suffix: strings.TrimPrefix(v, "*"),
			}}
		case strings.HasSuffix(v, "*"):
			sm = &security.StringMatch{MatchType: &security.StringMatch_Prefix{
				Prefix: strings.TrimSuffix(v, "*"),
			}}
		default:
			sm = &security.StringMatch{MatchType: &security.StringMatch_Exact{
				Exact: v,
			}}
		}
		res = append(res, sm)
	}
	return res
}

func stringToServiceAccountMatch(rules []string, ruleNamespace string) []*security.ServiceAccountMatch {
	res := make([]*security.ServiceAccountMatch, 0, len(rules))
	for _, v := range rules {
		ns, sa, ok := strings.Cut(v, "/")
		if ok {
			res = append(res, &security.ServiceAccountMatch{
				Namespace:      ns,
				ServiceAccount: sa,
			})
		} else {
			res = append(res, &security.ServiceAccountMatch{
				Namespace:      ruleNamespace,
				ServiceAccount: v,
			})
		}
	}
	return res
}

func stringToPort(rules []string) []uint32 {
	res := make([]uint32, 0, len(rules))
	for _, m := range rules {
		p, err := strconv.ParseUint(m, 10, 32)
		if err != nil || p > 65535 {
			continue
		}
		res = append(res, uint32(p))
	}
	return res
}

func stringToIP(rules []string) []*security.Address {
	res := make([]*security.Address, 0, len(rules))
	for _, m := range rules {
		if len(m) == 0 {
			continue
		}

		var (
			ipAddr        netip.Addr
			maxCidrPrefix uint32
		)

		if strings.Contains(m, "/") {
			ipp, err := netip.ParsePrefix(m)
			if err != nil {
				continue
			}
			ipAddr = ipp.Addr()
			maxCidrPrefix = uint32(ipp.Bits())
		} else {
			ipa, err := netip.ParseAddr(m)
			if err != nil {
				continue
			}

			ipAddr = ipa
			maxCidrPrefix = uint32(ipAddr.BitLen())
		}

		res = append(res, &security.Address{
			Address: ipAddr.AsSlice(),
			Length:  maxCidrPrefix,
		})
	}
	return res
}

func isMtlsModeUnset(mtls *v1beta1.PeerAuthentication_MutualTLS) bool {
	return mtls == nil || mtls.Mode == v1beta1.PeerAuthentication_MutualTLS_UNSET
}

func isMtlsModeStrict(mtls *v1beta1.PeerAuthentication_MutualTLS) bool {
	return mtls != nil && mtls.Mode == v1beta1.PeerAuthentication_MutualTLS_STRICT
}

func isMtlsModeDisable(mtls *v1beta1.PeerAuthentication_MutualTLS) bool {
	return mtls != nil && mtls.Mode == v1beta1.PeerAuthentication_MutualTLS_DISABLE
}

func isMtlsModePermissive(mtls *v1beta1.PeerAuthentication_MutualTLS) bool {
	return mtls != nil && mtls.Mode == v1beta1.PeerAuthentication_MutualTLS_PERMISSIVE
}
