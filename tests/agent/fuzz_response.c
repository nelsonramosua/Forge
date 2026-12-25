/* Feeds arbitrary bytes to the code that splits a response of the control plane. */
#define main forge_agent_main
#include "../../agent/src/forge_agent.c"
#undef main

#include <stdint.h>

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
    char *raw = malloc(size + 1);
    if (!raw) {
        return 0;
    }
    memcpy(raw, data, size);
    raw[size] = '\0';
    struct http_response response = {0};
    if (!parse_response(raw, size, &response) && strlen(response.body) > size) {
        abort();
    }
    http_response_free(&response);
    free(raw);
    return 0;
}
