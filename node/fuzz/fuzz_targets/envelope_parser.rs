#![no_main]

use libfuzzer_sys::fuzz_target;

// `fuzz_target!` expands to `#[no_mangle]` libFuzzer C entrypoints, so crate-level
// `#![forbid(unsafe_code)]` cannot be used here; the fuzz body and `cordova-node-protocol`
// remain strictly `forbid(unsafe_code)`.
#[forbid(unsafe_code)]
fn fuzz_envelope(data: &[u8]) {
    if let Ok(text) = std::str::from_utf8(data) {
        let _ = cordova_node_protocol::parse_and_validate_frame(text, None, 0);
    }
}

fuzz_target!(|data: &[u8]| {
    fuzz_envelope(data);
});
