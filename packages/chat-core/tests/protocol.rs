use chat_core::protocol::{chat, iam, provider};
use serde_json::json;

/** Verify ProtoJSON names, presence, oneof cases and int64 boundaries against generated types. */
#[test]
fn account_catalog_and_directory_contracts() {
    let membership: iam::TenantMembership = serde_json::from_value(json!({
        "tenant":{"id":"t","suspended":true},"member":{"role":"owner"}
    }))
    .unwrap();
    assert!(membership.tenant.unwrap().suspended);
    assert_eq!(membership.member.unwrap().role, "owner");
    let provider: provider::LlmProvider=serde_json::from_value(json!({
        "enabled":true,"responses":{"defaultModel":"m"},"capabilities":{"transport":"PROVIDER_TRANSPORT_HTTP"}
    })).unwrap();
    assert!(matches!(
        provider.protocol_config,
        Some(provider::llm_provider::ProtocolConfig::Responses(_))
    ));
    let page:chat::ListConversationsResponse=serde_json::from_value(json!({
        "items":[{"conversationId":"c","title":"t","waiting":true,"turnClock":"9007199254740999"}],"prevPageToken":"p"
    })).unwrap();
    assert_eq!(page.items[0].turn_clock, 9007199254740999);
    assert!(page.items[0].waiting);
    assert_eq!(page.prev_page_token, "p");
    use prost::Message;
    let original: chat::ListConversationsResponse =
        serde_json::from_value(json!({"items":[{"conversationId":"c","preview":"p"}]})).unwrap();
    assert_eq!(original.items[0].preview, "p");
    assert_eq!(original.items[0].encode_to_vec(), b"\x0a\x01c\x12\x01p");
}

#[test]
fn history_and_submission_use_top_level_forms_and_typed_attachments() {
    let history:chat::GetConversationResponse=serde_json::from_value(json!({
        "pendingAsks":[{"askId":"9007199254740999","questions":[{"id":"q"}]}],
        "items":[{"answeredAsk":{"messageId":"answer"}},{"user":{"attachments":[{"storageKey":"key","sizeBytes":"32"}]}}]
    })).unwrap();
    let form: &chat::PendingAsk = &history.pending_asks[0];
    assert_eq!(form.questions[0].id, "q");
    let Some(chat::chat_item::Content::AnsweredAsk(answer)) = &history.items[0].content else {
        panic!()
    };
    assert_eq!(answer.message_id, "answer");
    let Some(chat::chat_item::Content::User(user)) = &history.items[1].content else {
        panic!()
    };
    let attachment: &chat::ChatAttachment = &user.attachments[0];
    assert_eq!(attachment.size_bytes, 32);
    let request = chat::SubmitAskResponse {
        ask_id: form.ask_id,
        expected_revert_clock: Some(0),
        answers: Default::default(),
    };
    assert_eq!(
        serde_json::to_value(request).unwrap(),
        json!({"askId":"9007199254740999","expectedRevertClock":"0"})
    );
}

#[test]
fn watch_uses_the_generated_oneof_and_authoritative_tool_metadata() {
    let frame: chat::WatchTurnResponse = serde_json::from_value(json!({
        "offset":"5-0","tool":{"title":"Build","timeoutAt":"2026-12-29T01:00:00Z"}
    }))
    .unwrap();
    let Some(chat::watch_turn_response::Event::Tool(tool)) = frame.event else {
        panic!()
    };
    assert_eq!(tool.title, "Build");
    assert!(tool.timeout_at.is_some());
}

#[test]
fn tool_deadlines_round_trip_through_wire_and_json() {
    use prost::Message;

    for (input, expected) in [
        ("1970-01-01T08:00:00+08:00", "1970-01-01T00:00:00+00:00"),
        (
            "1969-12-31T23:59:59.123456789Z",
            "1969-12-31T23:59:59.123456789+00:00",
        ),
        (
            "2026-12-31T20:30:00.500-03:30",
            "2027-01-01T00:00:00.500+00:00",
        ),
    ] {
        let tool: chat::ChatTool = serde_json::from_value(json!({"timeoutAt":input})).unwrap();
        let bytes = tool.timeout_at.unwrap().encode_to_vec();
        let stamp = prost_types::Timestamp::decode(bytes.as_slice()).unwrap();
        assert_eq!(stamp, expected.parse().unwrap());
        let decoded = chat::ChatTool::decode(tool.encode_to_vec().as_slice()).unwrap();
        assert_eq!(
            serde_json::to_value(decoded).unwrap()["timeoutAt"],
            expected
        );
    }
    for invalid in [
        "0001-01-01T00:00:00+01:00",
        "9999-12-31T23:59:59-01:00",
        "2026-12-29",
        "2026-12-29T00:00:00",
        "2026-02-29T00:00:00Z",
        "2026-12-29T00:00:00+08",
    ] {
        assert!(serde_json::from_value::<chat::ChatTool>(json!({"timeoutAt":invalid})).is_err());
    }
    let mut tool: chat::ChatTool =
        serde_json::from_value(json!({"timeoutAt":"1970-01-01T00:00:00Z"})).unwrap();
    tool.timeout_at.as_mut().unwrap().nanos = -1;
    assert!(serde_json::to_value(tool).is_err());
}
