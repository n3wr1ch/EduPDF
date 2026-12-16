use std::{env, path::PathBuf, process::Command};

fn main() {
    println!("cargo:rerun-if-changed=src/resize.cpp");
    let object = PathBuf::from(env::var_os("OUT_DIR").unwrap()).join("resize.o");
    let mut clang = Command::new("clang++");
    if env::var("CARGO_CFG_TARGET_ARCH").unwrap() == "wasm32" {
        clang.args(["--target=wasm32-unknown-unknown", "-msimd128"]);
        // A worker trap is recoverable. Do not let corrupt JPEGs grow the
        // decoder heap without bound.
        println!("cargo:rustc-link-arg=--max-memory=100663296");
    }
    let status = clang
        .args([
            "-O3",
            "-ffp-contract=off",
            "-ffreestanding",
            "-fno-exceptions",
            "-fno-rtti",
            "-c",
            "src/resize.cpp",
            "-o",
        ])
        .arg(&object)
        .status()
        .unwrap();
    assert!(status.success());
    println!("cargo:rustc-link-arg={}", object.display());
}
