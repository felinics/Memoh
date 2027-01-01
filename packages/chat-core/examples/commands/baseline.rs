use prost::Message;
use prost_types::FileDescriptorSet;
use std::{error::Error, fs, path::Path, process::Command};

type Result<T> = std::result::Result<T, Box<dyn Error>>;

const LOCK: &str = include_str!("../../baseline.lock");

/** The original contract has its own immutable inputs. No current
 * schema, checkout layout or Git history participates in this descriptor. */
pub fn sources(dir: &Path) -> Result<Vec<String>> {
    let mut files = Vec::new();
    for entry in LOCK.lines().skip(1) {
        let (oid, name) = entry.split_once(' ').ok_or("Invalid baseline entry")?;
        if !name.ends_with(".proto")
            || name
                .split('/')
                .any(|p| matches!(p, "" | "." | "..") || p.contains(['\\', ':']))
        {
            return Err("Invalid schema name".into());
        }
        let path = format!("memoh/{name}");
        files.push(path.clone());
        if oid == "shared" {
            continue;
        }
        let source = fs::read(
            Path::new(env!("CARGO_MANIFEST_DIR"))
                .join("baseline")
                .join(&path),
        )?;
        let mut blob = sha1_smol::Sha1::from(format!("blob {}\0", source.len()));
        blob.update(&source);
        if blob.digest().to_string() != oid {
            return Err(format!("Baseline drift in {path}").into());
        }
        let target = dir.join(&path);
        fs::create_dir_all(target.parent().ok_or("Invalid schema path")?)?;
        fs::write(target, source)?;
    }
    Ok(files)
}

/** Package and decode exactly the two descriptors consumed by mobile clients. */
pub fn contracts(dir: &Path) -> Result<[(&'static str, FileDescriptorSet); 2]> {
    let pinned = tempfile::tempdir()?;
    let files = sources(pinned.path())?;
    let status = Command::new(protoc_bin_vendored::protoc_bin_path()?)
        .args(["--include_imports", "--include_source_info", "-o"])
        .arg(dir.join("baseline.bin"))
        .arg("-I")
        .arg(pinned.path())
        .arg("-I")
        .arg(protoc_bin_vendored::include_path()?)
        .arg("--descriptor_set_in")
        .arg(Path::new(env!("CARGO_MANIFEST_DIR")).join("baseline/shared.protoset"))
        .args(files)
        .status()?;
    if !status.success() {
        return Err("Could not compile the original mobile contract".into());
    }
    fs::copy(
        Path::new(env!("OUT_DIR")).join("protocol.bin"),
        dir.join("stream.bin"),
    )?;
    let read = |name| -> Result<_> {
        let bytes = fs::read(dir.join(format!("{name}.bin")))?;
        if name == "baseline"
            && LOCK.lines().next()
                != Some(sha1_smol::Sha1::from(&bytes).digest().to_string().as_str())
        {
            return Err("Original mobile descriptor changed".into());
        }
        Ok((name, FileDescriptorSet::decode(bytes.as_slice())?))
    };
    Ok([read("baseline")?, read("stream")?])
}
