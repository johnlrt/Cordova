#![forbid(unsafe_code)]

pub mod auth {
    pub use cordova_node_proxy::{
        build_http_client as build_proxy_http_client, build_rustls_config, effective_ca_cert_path,
    };
    pub use cordova_node_ws_client::{
        compute_proof, fetch_ws_access_token, poll_enrollment_token, poll_enrollment_token_until,
        start_enrollment, EnrollmentCreated, EnrollmentToken,
    };

    pub fn build_http_client(ca_cert: Option<&std::path::Path>) -> anyhow::Result<reqwest::Client> {
        build_proxy_http_client(ca_cert, None)
    }
}

pub mod backend {
    pub use cordova_node_inference::*;
}

pub mod config {
    pub use cordova_node_credentials::{
        default_config_path, default_model_dir, delete_config, generate_or_load_salt, load_config,
        load_settings, redact_proxy_url, save_config, save_config_with_keyring, save_settings,
        strip_proxy_password, NodeConfig, NodeSettings,
    };

    pub fn compute_hwid_hash(salt: &str) -> String {
        let hw = cordova_node_hardware::probe_hardware();
        cordova_node_hardware::compute_hwid_hash(salt, &hw)
    }
}

pub mod ws {
    pub use cordova_node_protocol::{Envelope, EnvelopeError};
    pub use cordova_node_ws_client::{
        local_hardware, run_node_loop, run_node_loop_with_ca, run_node_loop_with_options,
        run_one_session, run_one_session_with_options, ClientOptions,
    };
}
