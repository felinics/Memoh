//! The native host owns opaque handles and serializes calls to each handle.
use crate::Client;
use std::{
    ffi::{c_char, CString},
    ptr, slice, str,
};

#[no_mangle]
pub extern "C" fn memoh_client_new() -> *mut Client {
    Box::into_raw(Box::new(Client::new()))
}

/** # Safety
 * The pointer is null or a live handle returned by memoh_client_new with no calls in flight.
 */
#[no_mangle]
pub unsafe extern "C" fn memoh_client_free(client: *mut Client) {
    if !client.is_null() {
        let client = unsafe { Box::from_raw(client) };
        client.release_owner();
    }
}

/** # Safety
 * The host borrows a readable slice throughout the call and grants exclusive access to the client.
 */
unsafe fn with_input<T>(
    client: *mut Client,
    bytes: *const u8,
    len: usize,
    run: impl FnOnce(&mut Client, &[u8]) -> Option<*mut T>,
) -> *mut T {
    if client.is_null() || len > isize::MAX as usize || (len != 0 && bytes.is_null()) {
        return ptr::null_mut();
    }
    let data = if len == 0 {
        &[]
    } else {
        unsafe { slice::from_raw_parts(bytes, len) }
    };
    run(unsafe { &mut *client }, data).unwrap_or(ptr::null_mut())
}

fn result(reply: String) -> Option<*mut c_char> {
    CString::new(reply).ok().map(CString::into_raw)
}

/** # Safety
 * Use a unique live handle and a valid input slice. The result belongs to the caller.
 */
#[no_mangle]
pub unsafe extern "C" fn memoh_dispatch(
    client: *mut Client,
    bytes: *const u8,
    len: usize,
) -> *mut c_char {
    let dispatch =
        |c: &mut Client, data: &[u8]| result(c.dispatch(str::from_utf8(data).unwrap_or_default()));
    unsafe { with_input(client, bytes, len, dispatch) }
}

/** # Safety
 * Use a unique live handle and a valid input slice. Empty chunks may use a null pointer.
 */
#[no_mangle]
pub unsafe extern "C" fn memoh_feed(
    client: *mut Client,
    id: u32,
    status: u16,
    bytes: *const u8,
    len: usize,
    end: u8,
) -> *mut c_char {
    unsafe {
        with_input(client, bytes, len, |c, data| {
            result(c.feed(id, status, data, end != 0))
        })
    }
}

/** # Safety
 * Accepts null or an unmodified result from memoh_dispatch or memoh_feed exactly once.
 */
#[no_mangle]
pub unsafe extern "C" fn memoh_result_free(result: *mut c_char) {
    if !result.is_null() {
        drop(unsafe { CString::from_raw(result) });
    }
}

/** # Safety
 * The parent has exclusive access for the duration of this call. Supply a valid borrowed
 * JSON slice containing the captured userId, tenantId, scope and management intent.
 * A null return means the binding was refused. The caller owns a successful result. */
#[no_mangle]
pub unsafe extern "C" fn memoh_client_fork(
    parent: *mut Client,
    bytes: *const u8,
    len: usize,
) -> *mut Client {
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct Binding {
        scope: u32,
        user_id: String,
        tenant_id: String,
        management: bool,
    }
    let fork = |client: &mut Client, data: &[u8]| {
        let binding: Binding = serde_json::from_slice(data).ok()?;
        if binding.scope != client.scope() {
            return None;
        }
        let child = if binding.management {
            client.fork_management(&binding.user_id, &binding.tenant_id)
        } else {
            client.fork_chat(&binding.user_id, &binding.tenant_id)
        };
        Some(Box::into_raw(Box::new(child.ok()?)))
    };
    unsafe { with_input(parent, bytes, len, fork) }
}
