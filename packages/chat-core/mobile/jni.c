#include <jni.h>
#include <limits.h>
#include <stdint.h>
#include <string.h>
#include "MemohCore.h"

static void fail(JNIEnv *env, const char *reason) {
    if ((*env)->ExceptionCheck(env)) return;
    jclass type = (*env)->FindClass(env, "java/lang/IllegalStateException");
    if (type) (*env)->ThrowNew(env, type, reason);
}

JNIEXPORT jlong JNICALL Java_org_memoh_client_MemohClient_bind(
    JNIEnv *env, jobject owner, jlong handle, jbyteArray input
) {
    (void)owner;
    if (!handle || !input) {
        fail(env, "Invalid parent");
        return 0;
    }
    const jsize size = (*env)->GetArrayLength(env, input);
    jbyte *data = (*env)->GetByteArrayElements(env, input, NULL);
    if (!data) {
        fail(env, "Unavailable binding bytes");
        return 0;
    }
    MemohClient *page = memoh_client_fork((MemohClient *)(intptr_t)handle, (const uint8_t *)data, size);
    (*env)->ReleaseByteArrayElements(env, input, data, JNI_ABORT);
    if (!page && !(*env)->ExceptionCheck(env)) {
        jclass type = (*env)->FindClass(env, "java/util/concurrent/CancellationException");
        if (type) (*env)->ThrowNew(env, type, "Invalid or expired page binding");
    }
    return (jlong)(intptr_t)page;
}

JNIEXPORT jlong JNICALL Java_org_memoh_client_MemohClient_create(JNIEnv *env, jobject owner) {
    (void)env;
    (void)owner;
    return (jlong)(intptr_t)memoh_client_new();
}

JNIEXPORT void JNICALL Java_org_memoh_client_MemohClient_destroy(JNIEnv *env, jobject owner, jlong handle) {
    (void)env;
    (void)owner;
    memoh_client_free((MemohClient *)(intptr_t)handle);
}

/** The command channel has ID zero. Raw bytes preserve supplementary characters across JNI. */
JNIEXPORT jbyteArray JNICALL Java_org_memoh_client_MemohClient_invokeCore(
    JNIEnv *env, jobject owner, jlong handle, jlong id, jint status, jbyteArray input, jboolean end
) {
    (void)owner;
    MemohClient *client = (MemohClient *)(intptr_t)handle;
    if (!client || !input || id < 0 || id > UINT32_MAX || status < 0 || status > UINT16_MAX) {
        fail(env, "Invalid session or input");
        return NULL;
    }
    const jsize length = (*env)->GetArrayLength(env, input);
    jbyte *data = length ? (*env)->GetByteArrayElements(env, input, NULL) : NULL;
    if (length && !data) {
        fail(env, "Unavailable request bytes");
        return NULL;
    }
    char *result = id == 0
        ? memoh_dispatch(client, (const uint8_t *)data, length)
        : memoh_feed(client, (uint32_t)id, (uint16_t)status, (const uint8_t *)data, length, end);
    if (data) (*env)->ReleaseByteArrayElements(env, input, data, JNI_ABORT);
    if (!result) {
        fail(env, "Missing core result");
        return NULL;
    }
    const size_t size = strlen(result);
    jbyteArray output = size > INT_MAX ? NULL : (*env)->NewByteArray(env, (jsize)size);
    if (output) (*env)->SetByteArrayRegion(env, output, 0, (jsize)size, (const jbyte *)result);
    memoh_result_free(result);
    if (!output) fail(env, "Core result too large");
    return output;
}
