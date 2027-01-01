//! Ship the RPC types and route bindings without linking reflection into the device binary.
#[path = "commands/baseline.rs"]
mod baseline;
mod commands;
use serde_json::Value;
use std::{collections::BTreeMap, env, error::Error, fs, path::PathBuf};

fn main() -> Result<(), Box<dyn Error>> {
    let dir = PathBuf::from(env::args_os().nth(1).ok_or("Missing contract directory")?);
    if env::args_os().nth(2).as_deref() == Some("--sources".as_ref()) {
        fs::create_dir(&dir)?;
        baseline::sources(&dir)?;
        return Ok(());
    }
    fs::create_dir_all(&dir)?;
    for (name, descriptors) in baseline::contracts(&dir)? {
        let mut routes = BTreeMap::new();
        for file in &descriptors.file {
            for service in &file.service {
                let id = format!("{}.{}", file.package(), service.name());
                for method in &service.method {
                    let mut binding: Value =
                        serde_json::from_str(&chat_core::rpc_route(&id, method.name()))?;
                    if binding.is_null() {
                        continue;
                    }
                    let entry = binding.as_object_mut().ok_or("Invalid route")?;
                    let Some(Value::String(op)) = entry.remove("op") else {
                        return Err("Missing operation".into());
                    };
                    entry.insert("service".into(), id.clone().into());
                    entry.insert("method".into(), method.name().into());
                    entry.insert("request".into(), method.input_type().into());
                    entry.insert("response".into(), method.output_type().into());
                    if routes.insert(op, binding).is_some() {
                        return Err("Duplicate command".into());
                    }
                }
            }
        }
        if name == "stream" {
            commands::generate(&descriptors, &routes, &dir)?;
        }
        fs::write(
            dir.join(format!("{name}.json")),
            serde_json::to_vec_pretty(&routes)?,
        )?;
    }
    Ok(())
}
