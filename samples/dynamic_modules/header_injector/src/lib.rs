// Copyright Istio Authors. All Rights Reserved.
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

use envoy_proxy_dynamic_modules_rust_sdk::{
    abi::{
        envoy_dynamic_module_type_on_http_filter_request_headers_status as RequestHeadersStatus,
        envoy_dynamic_module_type_on_http_filter_response_headers_status as ResponseHeadersStatus,
    },
    EnvoyHttpFilter, HttpFilter, HttpFilterConfig,
};

#[cfg(not(test))]
use envoy_proxy_dynamic_modules_rust_sdk::EnvoyHttpFilterConfig;

#[cfg(not(test))]
envoy_proxy_dynamic_modules_rust_sdk::declare_init_functions!(init, new_http_filter_config);

const VERSION: &[u8] = env!("INJECTION_VERSION").as_bytes();

#[cfg(not(test))]
fn init() -> bool {
    true
}

#[cfg(not(test))]
fn new_http_filter_config<EC: EnvoyHttpFilterConfig, EHF: EnvoyHttpFilter>(
    _envoy: &mut EC,
    name: &str,
    config: &[u8],
) -> Option<Box<dyn HttpFilterConfig<EHF>>> {
    Some(Box::new(HeaderInjector::new(name, config)?))
}

struct HeaderInjector {
    response_header: String,
}

impl HeaderInjector {
    fn new(name: &str, config: &[u8]) -> Option<Self> {
        // The response header name comes from the filter config, so that seeing the header
        // on a response verifies that the filter config was distributed correctly.
        let config: serde_json::Value = serde_json::from_slice(config).ok()?;
        let response_header = config.get("responseHeader")?.as_str()?;
        if name != "header-injector" || response_header.is_empty() {
            return None;
        }
        Some(Self {
            response_header: response_header.to_string(),
        })
    }
}

impl<EHF: EnvoyHttpFilter> HttpFilterConfig<EHF> for HeaderInjector {
    fn new_http_filter(&self, _envoy: &mut EHF) -> Box<dyn HttpFilter<EHF>> {
        Box::new(HeaderInjector {
            response_header: self.response_header.clone(),
        })
    }
}

impl<EHF: EnvoyHttpFilter> HttpFilter<EHF> for HeaderInjector {
    fn on_request_headers(&self, envoy: &mut EHF, _end_of_stream: bool) -> RequestHeadersStatus {
        envoy.set_request_header("x-req-dynamic-injection", VERSION);
        RequestHeadersStatus::Continue
    }

    fn on_response_headers(&self, envoy: &mut EHF, _end_of_stream: bool) -> ResponseHeadersStatus {
        envoy.set_response_header(&self.response_header, VERSION);
        ResponseHeadersStatus::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use envoy_proxy_dynamic_modules_rust_sdk::MockEnvoyHttpFilter;

    #[test]
    fn injects_version_headers() {
        let config = HeaderInjector::new(
            "header-injector",
            br#"{"responseHeader":"x-configured-response"}"#,
        )
        .unwrap();
        let mut envoy = MockEnvoyHttpFilter::default();
        envoy
            .expect_set_request_header()
            .withf(|name, value| name == "x-req-dynamic-injection" && value == VERSION)
            .once()
            .return_const(true);
        envoy
            .expect_set_response_header()
            .withf(|name, value| name == "x-configured-response" && value == VERSION)
            .once()
            .return_const(true);
        let filter = config.new_http_filter(&mut envoy);
        assert_eq!(
            filter.on_request_headers(&mut envoy, true),
            RequestHeadersStatus::Continue
        );
        assert_eq!(
            filter.on_response_headers(&mut envoy, true),
            ResponseHeadersStatus::Continue
        );
    }

    #[test]
    fn rejects_invalid_config() {
        for (name, config) in [
            (
                "other-filter",
                br#"{"responseHeader":"x-configured-response"}"#.as_slice(),
            ),
            ("header-injector", b"invalid-json".as_slice()),
            ("header-injector", br#"{}"#.as_slice()),
            ("header-injector", br#"{"responseHeader":""}"#.as_slice()),
            ("header-injector", br#"{"responseHeader":1}"#.as_slice()),
            // A filter config that was not distributed as written, here nested in another object.
            (
                "header-injector",
                br#"{"wrapper":{"responseHeader":"x-configured-response"}}"#.as_slice(),
            ),
        ] {
            assert!(HeaderInjector::new(name, config).is_none());
        }
    }
}
