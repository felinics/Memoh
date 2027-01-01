#[path = "../examples/commands/baseline.rs"]
mod baseline;

/** The old service owns WatchTurn only in the original mobile contract. */
#[test]
fn packaged_services_match_their_wire_versions() {
    let dir = tempfile::tempdir().unwrap();
    let [("baseline", original), ("stream", current)] = baseline::contracts(dir.path()).unwrap()
    else {
        panic!("unexpected contract names");
    };
    let stream = "AgentStreamService";
    for (files, watch, observe) in [
        (&original, "AgentChatService", "AgentObservationService"),
        (&current, stream, stream),
    ] {
        let services = files.file.iter().flat_map(|f| &f.service);
        let owners = |method: &str| {
            services
                .clone()
                .filter(|s| s.method.iter().any(|m| m.name() == method))
                .map(|s| s.name())
                .collect::<Vec<_>>()
        };
        assert_eq!(owners("WatchTurn"), [watch]);
        assert_eq!(owners("Observe"), [observe]);
        let expected = usize::from(watch == stream);
        for method in [
            "DeleteConversation",
            "ListAcpEnvironments",
            "GetAcpClientUsage",
            "TransferProviderScope",
            "RegisterPushDevice",
            "UnregisterPushDevice",
            "SetLoginMFA",
            "CompleteLoginMFAWithRecoveryCode",
            "GetCliCatalog",
        ] {
            assert_eq!(owners(method).len(), expected, "{method}");
        }
    }
    let summary = original
        .file
        .iter()
        .flat_map(|f| &f.message_type)
        .find(|m| m.name() == "ConversationSummary")
        .unwrap();
    let preview = summary
        .field
        .iter()
        .find(|f| f.name() == "preview")
        .unwrap();
    assert_eq!(preview.number(), 2);
    assert_eq!(
        preview.r#type(),
        prost_types::field_descriptor_proto::Type::String
    );
}
