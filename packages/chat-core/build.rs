use std::{
    env, fs,
    path::{Path, PathBuf},
};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let root = Path::new("../../api/proto");
    let out = PathBuf::from(env::var("OUT_DIR")?);
    let descriptors = out.join("protocol.bin");
    println!("cargo:rerun-if-changed=baseline/schemas.txt");
    let files: Vec<_> = include_str!("baseline/schemas.txt")
        .lines()
        .map(|s| root.join("memoh").join(s))
        .collect();
    for file in &files {
        println!("cargo:rerun-if-changed={}", file.display());
    }
    let mut config = prost_build::Config::new();
    let mut schema = config
        .type_attribute(
            ".memoh.agentsession.v1.ChatPosition",
            "#[derive(PartialOrd, Ord)]",
        )
        .boxed(".memoh.agentsession.v1.ConversationIndexItem.item.anchor")
        .file_descriptor_set_path(&descriptors)
        .extern_path(".google.protobuf.Timestamp", "crate::protocol::Timestamp")
        .protoc_executable(protoc_bin_vendored::protoc_bin_path()?)
        .load_fds(
            &files,
            &[root.to_owned(), protoc_bin_vendored::include_path()?],
        )?;
    config.compile_fds(schema.clone())?;
    schema
        .file
        .retain(|file| file.name() == "google/protobuf/timestamp.proto");
    prost_build::Config::new()
        .compile_well_known_types()
        .disable_comments([".google.protobuf.Timestamp"])
        .compile_fds(schema)?;
    pbjson_build::Builder::new()
        .register_descriptors(&fs::read(descriptors)?)?
        .ignore_unknown_fields()
        .build(&[".memoh"])?;
    Ok(())
}
