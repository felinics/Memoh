use super::Turn;
use serde_json::{json, value::to_raw_value, Value};

const HIGH: i64 = 9_007_199_254_740_993;

fn order(turn: &Turn) -> Vec<usize> {
    let mut slots = Vec::new();
    turn.for_each_visible(|i, _| slots.push(i));
    slots
}

fn frame(event: Value) -> Box<serde_json::value::RawValue> {
    to_raw_value(&event).unwrap()
}

fn text(text: &str, offset: &str) -> Box<serde_json::value::RawValue> {
    frame(
        json!({"requestIndex":1, "outputIndex":HIGH, "requestBaseCommitIndex":HIGH,
        "textDelta":text, "offset":offset}),
    )
}

#[test]
fn only_unsigned_decimal_stream_positions_are_ordered() {
    let mut turn = Turn::subscription("owner".into(), true, false);
    turn.apply(&text("first", "2-1")).unwrap();
    assert!(turn.replayed("2-0"));
    assert!(turn.replayed("00000000000000000001-0"));
    let scenario: Value =
        serde_json::from_str(include_str!("../fixtures/watch-turn.json")).unwrap();
    for cursor in scenario["opaqueOffsets"].as_array().unwrap() {
        assert!(!turn.replayed(cursor.as_str().unwrap()), "{cursor}");
    }
}

#[test]
fn shared_turn_preview_and_resume_cursor() {
    let scenario: Value =
        serde_json::from_str(include_str!("../fixtures/watch-turn.json")).unwrap();
    let mut turn = Turn::subscription(scenario["messageId"].as_str().unwrap().into(), true, false);
    let batches = scenario["batches"].as_array().unwrap();
    assert!(!batches.is_empty());
    for batch in batches {
        for event in batch["events"].as_array().unwrap() {
            turn.apply(&to_raw_value(event).unwrap()).unwrap();
        }
        let mut rows = Vec::new();
        let mut commits = Vec::new();
        turn.for_each_visible(|i, _| {
            let slot = &turn.slots[i];
            commits.push(slot.commit.map(|clock| clock.to_string()));
            let value = match &slot.tool {
                Some(tool) => tool["resultJson"].clone(),
                None => json!(slot.text.borrow().as_str()),
            };
            rows.push(json!([slot.key, value]));
        });
        assert_eq!(
            json!({
                "afterOffset": turn.offset,
                "committedThrough": turn.through.to_string(),
                "completedClock": turn.completed.map(|clock| clock.to_string()),
                "commits": commits,
                "rows": rows,
            }),
            batch["expected"]
        );
    }
}

#[test]
fn reconnect_preserves_text_and_only_advances_on_a_cursor() {
    let mut stream = Turn::subscription("owner".into(), false, false);
    for i in 1..=10_000 {
        let offset = format!("{i}-0");
        let delta = text("🐈", &offset);
        assert_eq!(stream.apply(&delta).unwrap().unwrap().phase, "streaming");
        assert_eq!(stream.offset, offset);
        assert_eq!(stream.completed, None);
        assert!(!stream.applied);
        if i % 512 == 0 {
            assert!(stream.apply(&delta).unwrap().is_none());
            assert_eq!(stream.offset, offset);
        }
    }
    for event in [
        json!({"requestIndex":1,"outputIndex":HIGH,"reasoningDelta":"note","requestBaseCommitIndex":HIGH}),
        json!({"requestIndex":1,"outputIndex":HIGH-1,"textDelta":"first","requestBaseCommitIndex":HIGH}),
    ] {
        stream.apply(&frame(event)).unwrap();
    }
    assert_eq!(order(&stream), [1, 2, 0]);
    assert_eq!(stream.slots[0].text.borrow().as_str(), "🐈".repeat(10_000));
    assert_eq!(stream.slots[0].key, format!("reply:owner:1:{HIGH}"));
    assert_eq!(stream.offset, "10000-0");
    assert_eq!(stream.through, HIGH);
    let completed = |clock: i64| frame(json!({"completedTurnClock":clock,"offset":"z"}));
    assert!(matches!(
        stream.apply(&completed(0)),
        Err("invalid_turn_clock")
    ));
    assert_eq!(stream.offset, "10000-0");
    assert_eq!(stream.completed, None);
    stream.apply(&completed(i64::MAX)).unwrap();
    assert_eq!(stream.completed, Some(i64::MAX));
    assert!(!stream.applied);
}

#[test]
fn settlement_and_request_markers_have_different_lifetimes() {
    let mut stream = Turn::subscription("owner".into(), false, false);
    for event in [
        json!({"requestIndex":1,"outputIndex":"1","reasoningDelta":"\u{feff}"}),
        json!({"requestIndex":1,"outputIndex":"1","textDelta":"\u{85}"}),
        json!({"requestIndex":1,"requestCommitIndex":HIGH}),
    ] {
        stream.apply(&frame(event)).unwrap();
    }
    let call = |clock: i64, offset: &str| {
        frame(json!({"requestIndex":1,"toolCommitIndex":clock,
        "tool":{"instanceId":"call","name":"lookup","argumentsJson":"{}"}, "offset":offset}))
    };
    assert_eq!(
        stream.apply(&call(0, "")).unwrap().unwrap().phase,
        "executing"
    );
    assert_eq!(order(&stream), [1, 2]);
    assert_eq!(stream.slots[2].commit, Some(HIGH));
    assert_eq!(
        stream.apply(&call(HIGH + 1, "end")).unwrap().unwrap().phase,
        "executing"
    );
    assert_eq!(stream.slots[2].commit, Some(HIGH + 1));
    stream.clear();
    assert!(order(&stream).is_empty());
    assert_eq!(stream.offset, "end");
}

#[test]
fn snapshots_survive_later_deltas_and_release_without_copying_each_prefix() {
    let mut turn = Turn::subscription("owner".into(), false, false);
    turn.apply(&text("first🐾", "a")).unwrap();
    let early = turn.slots[0].snapshot();
    turn.apply(&text(" next", "b")).unwrap();
    let latest = turn.slots[0].snapshot();
    turn.clear();
    drop(turn);
    assert_eq!(early.read(), "first🐾");
    assert_eq!(latest.read(), "first🐾 next");
}

#[test]
fn full_tool_payload_is_recoverable_without_a_host_cache() {
    let mut turn = Turn::subscription("owner".into(), false, false);
    let call = |result: &str| {
        json!({
            "instanceId":"id","name":"search","argumentsJson":"{}","resultJson":result,"isError":!result.is_empty()
        })
    };
    for (result, clock, offset) in [("", 0, "a"), ("error", HIGH, "b"), ("", 0, "b")] {
        turn.apply(&frame(
            json!({"requestIndex":1,"tool":call(result),"toolCommitIndex":clock,"offset":offset}),
        ))
        .unwrap();
    }
    assert_eq!(order(&turn), [0]);
    assert_eq!(turn.slots[0].commit, Some(HIGH));
    assert_eq!(turn.slots[0].content()["tool"], call("error"));
}

#[test]
fn unchanged_overlap_reuses_the_user_but_same_length_edits_replace_it() {
    use crate::{conversation::Conversation, wire::response};
    let mut chat = Conversation::open("chat");
    let user = |id: &str| json!({"pos":{"commitIndex":"2"},"user":{"messageId":id}});
    let reply = json!({"pos":{"commitIndex":"3"},"finalText":"answer"});
    let read = |chat: &mut Conversation, head, items: Value| {
        let page = json!({"state":{"conversationId":"chat","headCommitIndex":head},
            "nextBefore":items[0]["pos"], "items":items})
        .to_string();
        chat.publish(response(page.as_bytes()).unwrap(), false, false, true)
            .unwrap();
    };
    read(
        &mut chat,
        "2",
        json!([{"pos":{"commitIndex":"1"},"finalText":"older"},user("a")]),
    );
    let original = chat.rows[1].user_id().unwrap().as_ptr();
    read(&mut chat, "3", json!([user("a"), reply]));
    assert_eq!(original, chat.rows[1].user_id().unwrap().as_ptr());
    read(&mut chat, "3", json!([user("b"), reply]));
    assert_eq!(chat.rows[1].user_id(), Some("b"));
}
