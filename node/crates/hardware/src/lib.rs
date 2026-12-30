#![forbid(unsafe_code)]

use cordova_contracts::{Arch, ComputeBackend, Hardware, Platform};
use sha2::{Digest, Sha256};
use std::io::Read;
use std::process::{Command, Stdio};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

const PROBE_TIMEOUT: Duration = Duration::from_secs(3);

fn run_command_with_timeout(program: &str, args: &[&str], timeout: Duration) -> Option<String> {
    let mut child = Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .ok()?;
    let deadline = Instant::now() + timeout;
    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                if !status.success() {
                    return None;
                }
                let mut stdout = child.stdout.take()?;
                let mut buf = Vec::new();
                stdout.read_to_end(&mut buf).ok()?;
                return Some(String::from_utf8_lossy(&buf).into_owned());
            }
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    return None;
                }
                std::thread::sleep(Duration::from_millis(25));
            }
            Err(_) => {
                let _ = child.kill();
                let _ = child.wait();
                return None;
            }
        }
    }
}

static STATIC_RAM_BYTES: OnceLock<u64> = OnceLock::new();
static STATIC_MACOS_GPU_NAME: OnceLock<Option<String>> = OnceLock::new();

pub fn probe_hardware() -> Hardware {
    let platform = match std::env::consts::OS {
        "windows" => Platform::Windows,
        "macos" => Platform::Macos,
        _ => Platform::Linux,
    };
    let arch = match std::env::consts::ARCH {
        "aarch64" => Arch::Aarch64,
        _ => Arch::X86_64,
    };
    let ram_bytes = probe_total_ram_bytes().max(1);

    // Try NVIDIA tooling via explicit argument array without shell interpolation.
    if let Some((gpu_name, total_vram, free_vram)) = probe_nvidia_smi() {
        return Hardware {
            platform,
            arch,
            backend: ComputeBackend::Cuda,
            gpu_name: Some(gpu_name),
            reported_total_vram_bytes: total_vram,
            reported_free_vram_bytes: free_vram,
            ram_bytes,
        };
    }

    // macOS Metal unified memory: report backend=metal without fabricating discrete VRAM.
    if matches!(platform, Platform::Macos) && probe_macos_metal_present() {
        return Hardware {
            platform,
            arch,
            backend: ComputeBackend::Metal,
            gpu_name: probe_macos_gpu_name(),
            reported_total_vram_bytes: 0,
            reported_free_vram_bytes: 0,
            ram_bytes,
        };
    }

    Hardware {
        platform,
        arch,
        backend: ComputeBackend::Cpu,
        gpu_name: None,
        reported_total_vram_bytes: 0,
        reported_free_vram_bytes: 0,
        ram_bytes,
    }
}

const DEFAULT_FALLBACK_RAM_BYTES: u64 = 8 * 1024 * 1024 * 1024;

fn detect_platform_ram_bytes() -> Option<u64> {
    #[cfg(target_os = "linux")]
    {
        if let Ok(meminfo) = std::fs::read_to_string("/proc/meminfo") {
            if let Some(bytes) = parse_linux_meminfo_bytes(&meminfo) {
                if bytes > 0 {
                    return Some(bytes);
                }
            }
        }
    }
    #[cfg(target_os = "macos")]
    {
        if let Some(txt) = run_command_with_timeout("sysctl", &["-n", "hw.memsize"], PROBE_TIMEOUT)
        {
            if let Ok(val) = txt.trim().parse::<u64>() {
                if val > 0 {
                    return Some(val);
                }
            }
        }
    }
    #[cfg(target_os = "windows")]
    {
        if let Some(txt) = run_command_with_timeout(
            "powershell",
            &[
                "-NoProfile",
                "-Command",
                "(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory",
            ],
            PROBE_TIMEOUT,
        ) {
            if let Ok(v) = txt.trim().parse::<u64>() {
                if v > 0 {
                    return Some(v);
                }
            }
        }
    }
    None
}

fn resolve_ram_bytes_or_default(detected: Option<u64>) -> u64 {
    match detected {
        Some(bytes) if bytes > 0 => bytes,
        _ => {
            eprintln!(
                "warn: failed to detect total system RAM on {}; falling back to {} bytes (8 GiB)",
                std::env::consts::OS,
                DEFAULT_FALLBACK_RAM_BYTES
            );
            DEFAULT_FALLBACK_RAM_BYTES
        }
    }
}

pub fn probe_total_ram_bytes() -> u64 {
    *STATIC_RAM_BYTES.get_or_init(|| resolve_ram_bytes_or_default(detect_platform_ram_bytes()))
}

pub fn parse_linux_meminfo_bytes(content: &str) -> Option<u64> {
    for line in content.lines() {
        if let Some(rest) = line.strip_prefix("MemTotal:") {
            let kb_str = rest.split_whitespace().next()?;
            let kb: u64 = kb_str.parse().ok()?;
            return kb.checked_mul(1024);
        }
    }
    None
}

pub fn parse_nvidia_smi_csv(line: &str) -> Option<(String, u64, u64)> {
    let parts: Vec<&str> = line.trim().split(',').map(|s| s.trim()).collect();
    if parts.len() < 3 || parts[0].is_empty() {
        return None;
    }
    let total_mib: u64 = parts[1].parse().ok()?;
    let free_mib: u64 = parts[2].parse().ok()?;
    Some((
        parts[0].to_string(),
        total_mib.saturating_mul(1024 * 1024),
        free_mib.saturating_mul(1024 * 1024),
    ))
}

pub fn parse_nvidia_smi_output(output: &str) -> Option<(String, u64, u64)> {
    let mut name_counts: Vec<(String, usize)> = Vec::new();
    let mut total_vram: u64 = 0;
    let mut free_vram: u64 = 0;
    let mut count: usize = 0;

    for (name, total, free) in output.lines().filter_map(parse_nvidia_smi_csv) {
        count += 1;
        total_vram = total_vram.saturating_add(total);
        free_vram = free_vram.saturating_add(free);
        if let Some((_, n)) = name_counts
            .iter_mut()
            .find(|(existing, _)| existing == &name)
        {
            *n += 1;
        } else {
            name_counts.push((name, 1));
        }
    }

    if count == 0 {
        return None;
    }

    let gpu_name = name_counts
        .into_iter()
        .map(
            |(name, n)| {
                if n > 1 {
                    format!("{n}x {name}")
                } else {
                    name
                }
            },
        )
        .collect::<Vec<_>>()
        .join(", ");

    Some((gpu_name, total_vram, free_vram))
}

fn probe_nvidia_smi() -> Option<(String, u64, u64)> {
    let txt = run_command_with_timeout(
        "nvidia-smi",
        &[
            "--query-gpu=name,memory.total,memory.free",
            "--format=csv,noheader,nounits",
        ],
        PROBE_TIMEOUT,
    )?;
    parse_nvidia_smi_output(&txt)
}

fn probe_macos_metal_present() -> bool {
    std::env::consts::OS == "macos" && std::env::consts::ARCH == "aarch64"
}

fn probe_macos_gpu_name() -> Option<String> {
    if std::env::consts::OS != "macos" {
        return None;
    }
    STATIC_MACOS_GPU_NAME
        .get_or_init(|| {
            let txt = run_command_with_timeout(
                "sysctl",
                &["-n", "machdep.cpu.brand_string"],
                PROBE_TIMEOUT,
            )?;
            let s = txt.trim().to_string();
            if s.is_empty() {
                None
            } else {
                Some(s)
            }
        })
        .clone()
}

pub fn compute_hwid_hash(salt: &str, hw: &Hardware) -> String {
    let host = std::env::var("HOSTNAME")
        .or_else(|_| std::env::var("COMPUTERNAME"))
        .unwrap_or_else(|_| "unknown-host".to_string());
    let input = format!(
        "cordova-hwid-v1:{}:{:?}:{:?}:{:?}:{}:{}",
        salt, hw.platform, hw.arch, hw.backend, hw.ram_bytes, host
    );
    let mut h = Sha256::new();
    h.update(input.as_bytes());
    hex::encode(h.finalize())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_hardware_probe_and_parsers() {
        let hw = probe_hardware();
        assert!(hw.ram_bytes > 0);
        if matches!(hw.backend, ComputeBackend::Cpu | ComputeBackend::Metal) {
            assert_eq!(hw.reported_total_vram_bytes, 0);
        }

        let mem = "MemTotal:       16384000 kB\nMemFree:        8000000 kB\n";
        assert_eq!(parse_linux_meminfo_bytes(mem), Some(16384000 * 1024));

        let nv = parse_nvidia_smi_csv("NVIDIA GeForce RTX 4090, 24564, 22100\n").unwrap();
        assert_eq!(nv.0, "NVIDIA GeForce RTX 4090");
        assert_eq!(nv.1, 24564 * 1024 * 1024);
        assert_eq!(nv.2, 22100 * 1024 * 1024);
    }

    #[test]
    fn test_parse_nvidia_smi_output_multi_gpu() {
        let single = "NVIDIA GeForce RTX 4090, 24564, 22100\n";
        assert_eq!(
            parse_nvidia_smi_output(single),
            Some((
                "NVIDIA GeForce RTX 4090".to_string(),
                24564 * 1024 * 1024,
                22100 * 1024 * 1024
            ))
        );

        let identical = "\
NVIDIA GeForce RTX 4090, 24564, 22100
NVIDIA GeForce RTX 4090, 24564, 20000
";
        assert_eq!(
            parse_nvidia_smi_output(identical),
            Some((
                "2x NVIDIA GeForce RTX 4090".to_string(),
                49128 * 1024 * 1024,
                42100 * 1024 * 1024
            ))
        );

        let mixed = "\
NVIDIA GeForce RTX 4090, 24564, 22100

malformed line
NVIDIA GeForce RTX 3090, 24576, 18000
NVIDIA GeForce RTX 4090, 24564, 15000
";
        assert_eq!(
            parse_nvidia_smi_output(mixed),
            Some((
                "2x NVIDIA GeForce RTX 4090, NVIDIA GeForce RTX 3090".to_string(),
                (24564 + 24576 + 24564) * 1024 * 1024,
                (22100 + 18000 + 15000) * 1024 * 1024
            ))
        );

        assert_eq!(parse_nvidia_smi_output("\n  \nbad,data\n"), None);
    }

    #[test]
    fn test_resolve_ram_bytes_or_default_fallback() {
        assert_eq!(
            resolve_ram_bytes_or_default(Some(32 * 1024 * 1024 * 1024)),
            32 * 1024 * 1024 * 1024
        );
        assert_eq!(
            resolve_ram_bytes_or_default(None),
            DEFAULT_FALLBACK_RAM_BYTES
        );
        assert_eq!(
            resolve_ram_bytes_or_default(Some(0)),
            DEFAULT_FALLBACK_RAM_BYTES
        );
    }
}
