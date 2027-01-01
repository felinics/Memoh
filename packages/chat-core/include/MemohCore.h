#ifndef MEMOH_CORE_H
#define MEMOH_CORE_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct MemohClient MemohClient;

/** Own one handle per credential container. Serialize calls, including destruction. */
MemohClient *memoh_client_new(void);
/** Bind a page to a verified identity. A rejected or stale binding returns NULL.
 * Each page starts at scope zero. Freeing the owner revokes all its pages. */
MemohClient *memoh_client_fork(MemohClient *parent, const uint8_t *binding, size_t length);
void memoh_client_free(MemohClient *client);

/** Input is borrowed until return. Free each UTF-8 JSON result exactly once with memoh_result_free. */
char *memoh_dispatch(MemohClient *client, const uint8_t *bytes, size_t length);
char *memoh_feed(MemohClient *client, uint32_t id, uint16_t status,
                 const uint8_t *bytes, size_t length, uint8_t end);
void memoh_result_free(char *result);

#ifdef __cplusplus
}
#endif
#endif
