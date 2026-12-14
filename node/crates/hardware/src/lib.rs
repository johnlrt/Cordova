#![forbid(unsafe_code)]

use cordova_contracts::{Arch, ComputeBackend, Hardware, Platform};
use sha2::{Digest, Sha256};
use std::process::Command;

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

pub fn probe_total_ram_bytes() -> u64 {
    #[cfg(target_os = "linux")]
    {
        if let Ok(meminfo) = std::fs::read_to_string("/proc/meminfo") {
            if let Some(bytes) = parse_linux_meminfo_bytes(&meminfo) {
                return bytes;
            }
        }
    }
    #[cfg(target_os = "macos")]
    {
        if let Ok(out) = Command::new("sysctl").args(["-n", "hw.memsize"]).output() {
            if out.status.success() {
                if let Ok(val) = String::from_utf8_lossy(&out.stdout).trim().parse::<u64>() {
                    return val;
                }
            }
        }
    }
    #[cfg(target_os = "windows")]
    {
        if let Ok(out) = Command::new("wmic")
            .args(["ComputerSystem", "get", "TotalPhysicalMemory", "/value"])
            .output()
        {
            if out.status.success() {
                let s = String::from_utf8_lossy(&out.stdout);
                for line in s.lines() {
                    if let Some(rest) = line.trim().strip_prefix("TotalPhysicalMemory=") {
                        if let Ok(v) = rest.trim().parse::<u64>() {
                            return v;
                        }
                    }
                }
            }
        }
    }
    8 * 1024 * 1024 * 1024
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

fn probe_nvidia_smi() -> Option<(String, u64, u64)> {
    let out = Command::new("nvidia-smi")
        .args([
            "--query-gpu=name,memory.total,memory.free",
            "--format=csv,noheader,nounits",
        ])
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let txt = String::from_utf8_lossy(&out.stdout);
    txt.lines().next().and_then(parse_nvidia_smi_csv)
}

fn probe_macos_metal_present() -> bool {
    std::env::consts::OS == "macos" && std::env::consts::ARCH == "aarch64"
}

fn probe_macos_gpu_name() -> Option<String> {
    if std::env::consts::OS != "macos" {
        return None;
    }
    let out = Command::new("sysctl")
        .args(["-n", "machdep.cpu.brand_string"])
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let s = String::from_utf8_lossy(&out.stdout).trim().to_string();
    if s.is_empty() {
        None
    } else {
        Some(s)
    }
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
}
