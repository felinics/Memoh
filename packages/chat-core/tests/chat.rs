use chat_core::rules::{admission, watch_outcome};

#[test]
fn admission_and_settlement_require_matching_receipts() {
    assert_eq!(admission("c", "m", "c", "m", "", "network"), "admitted");
    assert_eq!(admission("c", "m", "other", "m", "", "network"), "unknown");
    assert_eq!(
        admission("c", "m", "", "", "invalid_argument", "validation"),
        "rejected"
    );
    assert_eq!(watch_outcome("m", "other", "rpc.canceled"), "unconfirmed");
    assert_eq!(watch_outcome("m", "m", "rpc.canceled"), "cancelled");
}
