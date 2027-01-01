package org.memoh.client

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import java.io.File
import java.io.FileNotFoundException
import java.security.KeyStore
import java.security.MessageDigest
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import okhttp3.Cookie
import okhttp3.HttpUrl

/** One active owner per account slot. Bind each encrypted record to its origin and
 * lookup key. Files stay outside Android backup and logout destroys the slot key. */
class MemohKeyStore(context: Context, private val slot: java.util.UUID) : MemohRecoveryStore {
    private val root = context.applicationContext.noBackupFilesDir
    private val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }

    private fun digest(key: String) = Base64.getUrlEncoder().withoutPadding()
        .encodeToString(MessageDigest.getInstance("SHA-256").digest(key.encodeToByteArray()))

    private fun alias(origin: HttpUrl): String {
        require(origin.isHttps)
        return "org.memoh.v1.$slot." + digest(origin.toString())
    }

    private fun secret(alias: String, create: Boolean): SecretKey {
        val existing = store.getKey(alias, null)
        if (existing is SecretKey) return existing
        check(create) { "missing_storage_key" }
        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        generator.init(KeyGenParameterSpec.Builder(alias, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build())
        return generator.generateKey()
    }

    @Synchronized
    override fun read(origin: HttpUrl, key: String): ByteArray? = protectedStorage {
        val alias = alias(origin)
        val file = File(File(root, alias), digest(key))
        val data = try { AtomicFile(file).readFully() } catch (missing: FileNotFoundException) {
            if (file.exists()) throw missing
            return@protectedStorage null
        }
        check(data.size >= 28)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, secret(alias, false), GCMParameterSpec(128, data, 0, 12))
        cipher.updateAAD(file.name.encodeToByteArray())
        cipher.doFinal(data, 12, data.size - 12)
    }

    @Synchronized
    override fun write(origin: HttpUrl, key: String, value: ByteArray?) = protectedStorage {
        val alias = alias(origin)
        val file = File(File(root, alias), digest(key))
        val atomic = AtomicFile(file)
        if (value == null) {
            atomic.delete()
            check(!file.exists() && !File(file.path + ".bak").exists())
            return@protectedStorage
        }
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, secret(alias, true))
        cipher.updateAAD(file.name.encodeToByteArray())
        val iv = cipher.iv
        check(iv.size == 12)
        val encrypted = cipher.doFinal(value)
        val output = atomic.startWrite()
        try {
            output.write(iv)
            output.write(encrypted)
            atomic.finishWrite(output)
        } catch (failure: Exception) {
            atomic.failWrite(output)
            throw failure
        }
    }

    @Synchronized
    override fun erase(origin: HttpUrl) = protectedStorage {
        val alias = alias(origin)
        store.deleteEntry(alias)
        check(File(root, alias).deleteRecursively())
    }

    override fun load(origin: HttpUrl): List<Cookie> {
        val data = read(origin, "credential") ?: return emptyList()
        val cookie = checkNotNull(Cookie.parse(origin, data.decodeToString())) { "invalid_stored_cookie" }
        if (cookie.expiresAt > System.currentTimeMillis()) return listOf(cookie)
        write(origin, "credential", null)
        return emptyList()
    }

    override fun save(origin: HttpUrl, cookies: List<Cookie>) {
        require(cookies.size <= 1 && cookies.all {
            it.name == "__Host-memoh_sid" && it.secure && it.httpOnly && it.hostOnly && it.domain == origin.host &&
                it.path == "/" && it.persistent
        })
        write(origin, "credential", cookies.firstOrNull()?.toString()?.encodeToByteArray())
    }

    /** An I/O error in local storage must not trigger a transport retry. */
    private inline fun <T> protectedStorage(action: () -> T): T = try {
        action()
    } catch (failure: Exception) {
        throw IllegalStateException("storage_unavailable", failure)
    }
}
