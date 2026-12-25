/* Unit tests of the agent's JSON parser. */
#include "../../agent/src/json_parser.h"

#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int failures;

static void check(bool ok, const char *name) {
    printf("%s  %s\n", ok ? "PASS" : "FAIL", name);
    failures += !ok;
}

static bool accepts(const char *input) {
    json_value_t *value = json_parse(input, NULL);
    json_value_free(value);
    return value != NULL;
}

static bool refuses_all(const char *const *inputs) {
    bool ok = true;
    for (; *inputs; inputs++) {
        if (accepts(*inputs)) {
            printf("      accepted: %s\n", *inputs);
            ok = false;
        }
    }
    return ok;
}

static bool nested(int depth) {
    char *input = malloc((size_t)depth * 2 + 1);
    if (!input) {
        return false;
    }
    memset(input, '[', (size_t)depth);
    memset(input + depth, ']', (size_t)depth);
    input[depth * 2] = '\0';
    bool ok = accepts(input);
    free(input);
    return ok;
}

static bool string_is(const char *input, const char *want) {
    json_value_t *value = json_parse(input, NULL);
    char *text = json_value_strdup(value);
    bool ok = text && strcmp(text, want) == 0;
    free(text);
    json_value_free(value);
    return ok;
}

static bool long_is(const char *input, bool fits, long want) {
    json_value_t *value = json_parse(input, NULL);
    long got = 0;
    bool ok = value && json_value_as_long(value, &got) == fits && (!fits || got == want);
    json_value_free(value);
    return ok;
}

int main(void) {
    const char *const structure[] = {"", " ", "[", "{", "]", "[1,]", "[,1]", "[1 2]", "{\"a\"}", "{\"a\":}", "{\"a\":1,}", "{a:1}", "[] []", "tru", "nullx", "\v[]", NULL};
    const char *const numbers[] = {"-", "+1", "01", "-01", "1.", ".5", "1e", "1e+", "0x10", "-nan", "-inf", "-infinity", "1e999", NULL};
    const char *const strings[] = {"\"", "\"\\", "\"\\x\"", "\"\\u12\"", "\"\\u12", "\"\\ud800\"", "\"\\udc00\"", "\"\\ud800\\u0041\"", "\"\\u0000\"", "{\"a\\u0000b\":1}", "\"\n\"", NULL};
    check(refuses_all(structure), "malformed structures are refused");
    check(refuses_all(numbers), "only JSON numbers are accepted");
    check(refuses_all(strings), "malformed strings and zero characters are refused");
    check(nested(64) && !nested(65), "nesting is limited");
    check(!nested(500000), "very deep nesting does not crash");
    check(string_is("\"a\\u00e9\\ud83d\\ude00\\n\\/\"", "a\xc3\xa9\xf0\x9f\x98\x80\n/"), "escapes become UTF-8");
    check(long_is(" -12 ", true, -12) && long_is("2e3", true, 2000), "integers are read");
    check(long_is("-9223372036854775808", LONG_MIN < -2147483648L, LONG_MIN) && long_is("9223372036854775808", false, 0), "integers that do not fit are refused");

    json_value_t *value = json_parse("\"abc\"", NULL);
    char exact[4], small[3];
    check(json_value_as_string(value, exact, sizeof(exact)) && !json_value_as_string(value, small, sizeof(small)), "a string that does not fit is not cut");
    json_value_free(value);
    return failures ? 1 : 0;
}
