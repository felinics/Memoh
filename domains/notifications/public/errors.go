package public

// Stable machine-readable error codes owned by the OSS notifications domain.
const (
	// CodeInvalidInput indicates validation failure on an inbox or preference request or template payload.
	CodeInvalidInput = "notifications.invalid_input"
	// CodeInboxItemNotFound indicates the target personal inbox item does not exist.
	CodeInboxItemNotFound = "notifications.inbox_item_not_found"
	// CodeMandatoryCategory indicates the caller attempted to modify a non-opt-outable required category.
	CodeMandatoryCategory = "notifications.mandatory_category"
	// CodePreconditionFailed indicates a state or runtime precondition prevented the requested operation.
	CodePreconditionFailed = "notifications.precondition_failed"
	// CodeStoreFailed indicates an unexpected persistence failure in notifications.
	CodeStoreFailed = "notifications.store_failed"
)
