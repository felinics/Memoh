package org.memoh.client

import java.io.Closeable

/** Own one instance per credential container. Pass UTF-8 JSON and raw HTTP chunks without JNI string conversion. */
class MemohClient private constructor(page: Long?) : Closeable {
    constructor() : this(null)
    companion object {
        init { System.loadLibrary("memoh_core") }
    }

    private var handle = page ?: create()
    private external fun bind(handle: Long, bytes: ByteArray): Long
    @Synchronized
    internal fun fork(binding: String) = MemohClient(bind(active(), binding.encodeToByteArray()))

    private external fun create(): Long
    private external fun destroy(handle: Long)
    private external fun invokeCore(handle: Long, id: Long, status: Int, bytes: ByteArray, end: Boolean): ByteArray

    private fun active(): Long {
        check(handle != 0L) { "Closed client" }
        return handle
    }

    @Synchronized
    fun dispatch(command: String): String =
        invokeCore(active(), 0, 0, command.encodeToByteArray(), true).decodeToString()

    @Synchronized
    fun feed(id: Long, status: Int, bytes: ByteArray, end: Boolean): String {
        require(id in 1..0xffff_ffffL && status in 0..65535)
        return invokeCore(active(), id, status, bytes, end).decodeToString()
    }

    @Synchronized
    override fun close() {
        if (handle != 0L) {
            destroy(handle)
            handle = 0L
        }
    }
}
