//! Generate the public RPC command surface from the same descriptors that drive the
//! request checker. Timestamps and 64-bit numbers retain their ProtoJSON spelling.
use prost_types::{
    field_descriptor_proto::{Label, Type},
    DescriptorProto, FileDescriptorSet,
};
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet},
    error::Error,
    fmt::Write,
    fs,
    path::Path,
};

type Result<T> = std::result::Result<T, Box<dyn Error>>;

struct Field {
    key: String,
    swift: String,
    kotlin: String,
    expr: String,
}

impl Field {
    fn scalar(key: &str, swift: &str, kotlin: &str) -> Self {
        Self {
            key: key.into(),
            swift: swift.into(),
            kotlin: kotlin.into(),
            expr: key.into(),
        }
    }

    fn text(key: &str) -> Self {
        Self::scalar(key, "String", "String")
    }

    fn encoded(mut self, suffix: &str) -> Self {
        self.expr = format!("{}?.{suffix}", self.key);
        self
    }

    fn repeated(mut self, ty: Type) -> Result<Self> {
        let conversion = match ty {
            Type::String => "let { JSONArray(it) }",
            Type::Message => "let { list -> JSONArray(list.map { it.fields }) }",
            Type::Enum => "let { list -> JSONArray(list.map { it.name }) }",
            _ => return Err("Unsupported repeated type".into()),
        };
        self.swift = format!("[{}]", self.swift);
        self.kotlin = format!("List<{}>", self.kotlin);
        Ok(self.encoded(conversion))
    }
}

#[derive(Default)]
struct Types<'a> {
    messages: BTreeMap<String, &'a DescriptorProto>,
    enums: BTreeMap<String, Vec<&'a str>>,
    needed: BTreeSet<String>,
}

impl<'a> Types<'a> {
    fn new(set: &'a FileDescriptorSet) -> Self {
        let mut types = Self::default();
        for file in &set.file {
            let prefix = format!(".{}.", file.package());
            for message in &file.message_type {
                types
                    .messages
                    .insert(format!("{prefix}{}", message.name()), message);
            }
            for ty in &file.enum_type {
                types.enums.insert(
                    format!("{prefix}{}", ty.name()),
                    ty.value.iter().map(|v| v.name()).collect(),
                );
            }
        }
        types
    }

    fn fields(&mut self, name: &str) -> Result<Vec<Field>> {
        let message = self
            .messages
            .get(name)
            .ok_or_else(|| format!("Unknown request {name}"))?;
        let mut fields = Vec::new();
        for f in &message.field {
            let key = f.json_name();
            let ty = f.type_name();
            let map = message.nested_type.iter().find(|m| {
                ty.ends_with(&format!(".{}", m.name()))
                    && m.options.as_ref().is_some_and(|o| o.map_entry())
            });
            if let Some(entry) = map {
                if entry
                    .field
                    .iter()
                    .any(|field| field.r#type() != Type::String)
                {
                    return Err("Unsupported map".into());
                }
                let map = Field::scalar(key, "[String:String]", "Map<String,String>");
                fields.push(map.encoded("let { JSONObject(it) }"));
                continue;
            }
            let value = match f.r#type() {
                Type::Bool => Field::scalar(key, "Bool", "Boolean"),
                Type::Int32 => Field::scalar(key, "Int32", "Int"),
                Type::String | Type::Int64 | Type::Uint64 => Field::text(key),
                Type::Message if ty == ".google.protobuf.Timestamp" => Field::text(key),
                Type::Bytes => Field::scalar(key, "Data", "ByteArray")
                    .encoded("let { Base64.getEncoder().encodeToString(it) }"),
                Type::Enum | Type::Message => {
                    self.needed.insert(ty.into());
                    let full = type_name(ty);
                    let member = if f.r#type() == Type::Enum {
                        "name"
                    } else {
                        "fields"
                    };
                    Field::scalar(key, &full, &full).encoded(member)
                }
                _ => return Err(format!("Unsupported field {name}.{key}").into()),
            };
            fields.push(if f.label() == Label::Repeated {
                value.repeated(f.r#type())?
            } else {
                value
            });
        }
        Ok(fields)
    }
}

fn type_name(full: &str) -> String {
    format!("MemohInput{}", full.rsplit('.').next().unwrap_or_default())
}

fn swift_name(name: &str) -> &str {
    match name {
        "protocol" => "`protocol`",
        _ => name,
    }
}

/** Commands and nested inputs use the same optional parameters. Only commands carry a scope. */
fn parameters(fields: &[Field], command: bool) -> (String, String) {
    let mut swift = Vec::new();
    let mut kotlin = Vec::new();
    if command {
        swift.push("scope: UInt32".to_owned());
        kotlin.push("scope: Long".to_owned());
    }
    for f in fields {
        swift.push(format!("{}: {}? = nil", swift_name(&f.key), f.swift));
        kotlin.push(format!("{}: {}? = null", f.key, f.kotlin));
    }
    (swift.join(", "), kotlin.join(", "))
}

/** Every call requires the scope captured by the caller. The generated code has no
 * transport, retry policy, token storage or copy of the domain state machine. */
pub fn generate(
    set: &FileDescriptorSet,
    routes: &BTreeMap<String, Value>,
    dir: &Path,
) -> Result<()> {
    let mut types = Types::new(set);
    let mut swift = String::from(
        r#"// Generated from the selected RPC descriptors. Do not edit.
import Foundation

public struct MemohCommand: Sendable {
    public let data: Data
    private init(_ fields: [String: Any]) throws {
        data = try JSONSerialization.data(withJSONObject: fields)
    }
    private static func field<T: Encodable>(_ value: T) throws -> Any {
        try JSONSerialization.jsonObject(with: JSONEncoder().encode(value), options: [.fragmentsAllowed])
    }
"#,
    );
    let mut kotlin = String::from(
        r#"// Generated from the selected RPC descriptors. Do not edit.
package org.memoh.client

import java.util.Base64
import org.json.JSONArray
import org.json.JSONObject

class MemohCommand private constructor(internal val fields: JSONObject) {
    companion object {
"#,
    );
    let mut commands = BTreeMap::new();
    for (op, route) in routes {
        let mut fields = types.fields(route["request"].as_str().ok_or("Missing request")?)?;
        if op == "detail" {
            fields.retain(|f| f.key == "conversationId");
        }
        if op == "fork" {
            fields.push(Field::text("targetMessageId"));
        }
        if route["tenant"] == true
            && !matches!(op.as_str(), "registerPushDevice" | "unregisterPushDevice")
        {
            fields.push(Field::text("requestTenant"));
        }
        commands.insert(op.as_str(), fields);
    }
    for op in [
        "agents",
        "history",
        "older",
        "resume",
        "restoreInput",
        "checkpoint",
        "sessionHint",
        "follow",
        "transcript",
    ] {
        commands.insert(op, Vec::new());
    }
    let oauth = [
        "provider",
        "returnTo",
        "inviteToken",
        "signupInviteCode",
        "locale",
    ];
    commands.insert("oauthStart", oauth.into_iter().map(Field::text).collect());
    commands.insert("selectTenant", vec![Field::text("tenantId")]);
    commands.insert("draft", vec![Field::text("text")]);
    let flag = |key| Field::scalar(key, "Bool", "Boolean");
    commands.insert("protocol", vec![flag("streamService")]);
    commands.insert(
        "directory",
        vec![
            Field::scalar("pageSize", "Int32", "Int"),
            flag("more"),
            flag("includeArchived"),
            Field::text("pinnedIds").repeated(Type::String)?,
        ],
    );
    for (name, fields) in commands {
        let (swift_args, kotlin_args) = parameters(&fields, true);
        let function = swift_name(name);
        writeln!(
            swift,
            "    public static func {function}({swift_args}) throws -> Self {{"
        )?;
        write!(kotlin, "        fun {name}({kotlin_args}) = MemohCommand(")?;
        let binding = if fields.is_empty() && name != "sessions" {
            "let"
        } else {
            "var"
        };
        writeln!(
            swift,
            "        {binding} fields: [String: Any] = [\"scope\": scope, \"op\": \"{name}\"]"
        )?;
        writeln!(
            kotlin,
            "JSONObject().put(\"scope\", scope).put(\"op\", \"{name}\")"
        )?;
        if name == "sessions" {
            writeln!(swift, "        fields[\"projectDirectory\"] = true")?;
            writeln!(kotlin, "            .put(\"projectDirectory\", true)")?;
        }
        for f in &fields {
            writeln!(
                swift,
                "        if let value = {} {{ fields[\"{}\"] = try field(value) }}",
                swift_name(&f.key),
                f.key
            )?;
            writeln!(kotlin, "            .put(\"{}\", {})", f.key, f.expr)?;
        }
        swift.push_str("        return try Self(fields)\n    }\n");
        kotlin.push_str("        )\n");
    }
    swift.push_str("}\n");
    kotlin.push_str("    }\n}\n");
    let mut emitted = BTreeSet::new();
    while let Some(ty) = types.needed.pop_first() {
        if !emitted.insert(ty.clone()) {
            continue;
        }
        let name = type_name(&ty);
        if let Some(choices) = types.enums.get(&ty) {
            writeln!(
                swift,
                "public enum {name}: String, Encodable, Sendable {{ case {} }}",
                choices.join(", ")
            )?;
            writeln!(kotlin, "enum class {name} {{ {} }}", choices.join(", "))?;
            continue;
        }
        let fields = types.fields(&ty)?;
        writeln!(swift, "public struct {name}: Encodable, Sendable {{")?;
        for f in &fields {
            writeln!(swift, "    public let {}: {}?", swift_name(&f.key), f.swift)?;
        }
        let (swift_args, kotlin_args) = parameters(&fields, false);
        writeln!(swift, "    public init({swift_args}) {{")?;
        writeln!(
            kotlin,
            "class {name}({kotlin_args}) {{\n    internal val fields = JSONObject()"
        )?;
        for f in &fields {
            writeln!(swift, "        self.{} = {}", f.key, swift_name(&f.key))?;
            writeln!(kotlin, "        .put(\"{}\", {})", f.key, f.expr)?;
        }
        swift.push_str("    }\n}\n");
        kotlin.push_str("}\n");
    }
    fs::write(dir.join("MemohCommands.swift"), swift)?;
    fs::write(dir.join("MemohCommands.kt"), kotlin)?;
    Ok(())
}

/** The override mask is a list of ProtoJSON enum names on both platforms. */
#[test]
fn model_override_masks_use_typed_enum_lists() {
    use prost::Message;
    let set =
        FileDescriptorSet::decode(&include_bytes!(concat!(env!("OUT_DIR"), "/protocol.bin"))[..])
            .unwrap();
    let fields = Types::new(&set)
        .fields(".memoh.llmrequests.v1.ModelOverrideRule")
        .unwrap();
    let clear = fields.iter().find(|field| field.key == "clear").unwrap();
    assert_eq!(clear.swift, "[MemohInputModelOverrideClearField]");
    assert_eq!(clear.kotlin, "List<MemohInputModelOverrideClearField>");
    assert_eq!(
        clear.expr,
        "clear?.let { list -> JSONArray(list.map { it.name }) }"
    );
}
