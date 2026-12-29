use std::env;
use std::path::{Path, PathBuf};

fn find_libtaos() -> Option<PathBuf> {
    if let Ok(v) = env::var("TAOS_LIBRARY") {
        let p = PathBuf::from(v.trim());
        if p.is_file() {
            return Some(p);
        }
    }
    let mut dirs: Vec<PathBuf> = Vec::new();
    if let Ok(home) = env::var("TAOS_HOME") {
        let p = PathBuf::from(home);
        dirs.push(p.join("lib"));
        dirs.push(p.join("lib64"));
        dirs.push(p);
    }
    for d in [
        "/usr/local/taos/lib",
        "/usr/lib",
        "/usr/lib/x86_64-linux-gnu",
        "/usr/local/lib",
        "/opt/taos/lib",
    ] {
        dirs.push(PathBuf::from(d));
    }
    for dir in dirs {
        for name in ["libtaos.so", "libtaos.so.1", "libtaos.so.3"] {
            let p = dir.join(name);
            if p.is_file() {
                return Some(p);
            }
        }
    }
    None
}

fn main() {
    println!("cargo:rerun-if-env-changed=TAOS_LIBRARY");
    println!("cargo:rerun-if-env-changed=TAOS_HOME");
    println!("cargo:rerun-if-env-changed=MOON_WITH_TAOS");
    println!("cargo:rustc-check-cfg=cfg(moon_have_taos)");

    let enabled = env::var("MOON_WITH_TAOS").map(|v| v != "0" && v != "false").unwrap_or(true);
    if enabled {
        if let Some(lib) = find_libtaos() {
            let dir = lib.parent().unwrap_or_else(|| Path::new("."));
            println!("cargo:rustc-link-search=native={}", dir.display());
            println!("cargo:rustc-link-lib=dylib=taos");
            let dir_str = dir.display().to_string();
            println!("cargo:rustc-link-arg=-Wl,-rpath,{}", dir_str);
            // Also make tests/binaries find companion native libs (TDengine 3.4 split).
            for extra in ["/tmp/opencode/taos3439/usr/local/lib", "/usr/local/taos/lib", "/usr/local/lib"] {
                if Path::new(extra).is_dir() {
                    println!("cargo:rustc-link-arg=-Wl,-rpath,{}", extra);
                }
            }
            println!("cargo:rustc-cfg=moon_have_taos");
        }
    }
}
