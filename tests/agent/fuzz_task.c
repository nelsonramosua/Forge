/* Feeds arbitrary JSON to the parser and to everything the agent does with a parsed task. */
#define main forge_agent_main
#include "../../agent/src/forge_agent.c"
#undef main

#include <stdint.h>

static size_t visit(const json_value_t *value) {
    char text[16];
    long number = 0;
    double real = 0;
    json_value_as_string(value, text, sizeof(text));
    json_value_as_long(value, &number);
    json_value_as_double(value, &real);
    char *copy = json_value_strdup(value);
    size_t seen = copy ? strlen(copy) : 1;
    free(copy);
    for (size_t i = 0; i < json_array_size(value); i++) {
        seen += visit(json_array_get(value, i));
    }
    for (size_t i = 0; i < json_object_size(value); i++) {
        seen += strlen(json_object_key_at(value, i)) + visit(json_object_value_at(value, i));
    }
    return seen;
}

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
    /* An exact allocation, so that reading one byte too many is an error. */
    char *input = malloc(size + 1);
    if (!input) {
        return 0;
    }
    memcpy(input, data, size);
    input[size] = '\0';
    json_value_t *value = json_parse(input, NULL);
    if (value) {
        visit(value);
        json_value_free(value);
    }
    struct task task;
    char error[256];
    parse_task(input, &task, error, sizeof(error));
    task_free(&task);
    free(input);
    return 0;
}
