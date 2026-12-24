#define _GNU_SOURCE

/*
 * forge-agent runs on worker hosts. It polls the control plane for tasks,
 * checks out allowed repositories, invokes forge-build-runner for isolated
 * builds, asks forge-launcher to run apps, health-checks them, and exposes
 * worker metrics.
 */

#include <arpa/inet.h>
#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <netdb.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <sys/types.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include "json_parser.h"

#define MAX_COMMANDS 32
#define MAX_ENV 64
#define MAX_CHILD_ENV 16
#define READ_CHUNK 4096
#define LAUNCHER_MAX_MESSAGE (128 * 1024)
#define CHILD_PATH "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

struct agent_config {
    char control_url[256];
    char agent_id[128];
    char token[256];
    char runner_path[256];
    char metrics_socket[256];
    char app_root[512];
    char launcher_socket[108];
    char advertised_address[128];
    int poll_sleep_seconds;
    int build_timeout_seconds;
};

struct http_response {
    int status;
    char *body;
};

struct env_pair {
    char *key;
    char *value;
};

struct task {
    long id;
    long deployment_id;
    char type[32];
    char action[32];
    char request_id[128];
    char app_name[128];
    char repo_url[512];
    char repo_full_name[256];
    bool repo_credential_required;
    char commit_sha[128];
    char workdir[512];
    char run_command[1024];
    char health_path[256];
    char health_interval[32];
    char health_timeout[32];
    int health_retries;
    int port;
    long memory_bytes;
    double cpu;
    char *build_commands[MAX_COMMANDS];
    int build_command_count;
    struct env_pair env[MAX_ENV];
    int env_count;
};

struct repo_credential {
    bool has_credential;
    char username[128];
    char password[1024];
};

struct metrics_state {
    pthread_mutex_t mu;
    double cpu_used;
    long memory_used;
    long memory_capacity;
    int running_processes;
    time_t last_heartbeat;
};

enum capture_program {
    CAPTURE_GIT,
    CAPTURE_RUNNER,
};

static int run_stop_task(const struct agent_config *cfg, const struct task *task);
static void sleep_millis(long ms);
static bool is_commit_sha(const char *value);

static volatile sig_atomic_t running = 1;
static struct metrics_state metrics = {.mu = PTHREAD_MUTEX_INITIALIZER};

static void secure_zero(void *ptr, size_t len) {
    /* Keep secrets out of reusable heap/stack memory after HTTP responses or env setup. */
    volatile unsigned char *p = (volatile unsigned char *)ptr;
    while (len--) {
        *p++ = 0;
    }
}

static void on_signal(int signo) {
    (void)signo;
    running = 0;
}

static const char *env_or(const char *key, const char *fallback) {
    const char *value = getenv(key);
    return value && value[0] ? value : fallback;
}

static void load_config(struct agent_config *cfg) {
    memset(cfg, 0, sizeof(*cfg));
    snprintf(cfg->control_url, sizeof(cfg->control_url), "%s", env_or("FORGE_CONTROL_PLANE_URL", "http://127.0.0.1:8080"));
    snprintf(cfg->token, sizeof(cfg->token), "%s", env_or("FORGE_AGENT_TOKEN", ""));
    snprintf(cfg->runner_path, sizeof(cfg->runner_path), "%s", env_or("FORGE_RUNNER_PATH", "./bin/forge-build-runner"));
    snprintf(cfg->metrics_socket, sizeof(cfg->metrics_socket), "%s", env_or("FORGE_METRICS_SOCKET", "/tmp/forge-agent-metrics.sock"));
    snprintf(cfg->app_root, sizeof(cfg->app_root), "%s", env_or("FORGE_AGENT_APP_ROOT", "/var/lib/forge-apps"));
    snprintf(cfg->launcher_socket, sizeof(cfg->launcher_socket), "%s", env_or("FORGE_LAUNCHER_SOCKET", "/run/forge-launcher/launcher.sock"));
    snprintf(cfg->advertised_address, sizeof(cfg->advertised_address), "%s", env_or("FORGE_AGENT_ADDRESS", ""));
    cfg->poll_sleep_seconds = atoi(env_or("FORGE_AGENT_POLL_SECONDS", "2"));
    if (cfg->poll_sleep_seconds <= 0) {
        cfg->poll_sleep_seconds = 2;
    }
    cfg->build_timeout_seconds = atoi(env_or("FORGE_BUILD_TIMEOUT", "0"));
    if (cfg->build_timeout_seconds < 0) {
        cfg->build_timeout_seconds = 0;
    }
    const char *agent_id = getenv("FORGE_AGENT_ID");
    if (agent_id && agent_id[0]) {
        snprintf(cfg->agent_id, sizeof(cfg->agent_id), "%s", agent_id);
    } else if (gethostname(cfg->agent_id, sizeof(cfg->agent_id) - 1) < 0) {
        snprintf(cfg->agent_id, sizeof(cfg->agent_id), "forge-agent");
    }
}

static char *json_escape(const char *input) {
    size_t len = strlen(input);
    char *out = calloc(1, len * 6 + 1);
    if (!out) {
        return NULL;
    }
    char *p = out;
    for (const unsigned char *s = (const unsigned char *)input; *s; s++) {
        switch (*s) {
            case '\\':
            case '"':
                *p++ = '\\';
                *p++ = (char)*s;
                break;
            case '\n':
                *p++ = '\\';
                *p++ = 'n';
                break;
            case '\r':
                *p++ = '\\';
                *p++ = 'r';
                break;
            case '\t':
                *p++ = '\\';
                *p++ = 't';
                break;
            default:
                if (*s >= 32) {
                    *p++ = (char)*s;
                } else {
                    p += snprintf(p, 7, "\\u%04x", *s);
                }
        }
    }
    return out;
}

static char *format_json(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    int needed = vsnprintf(NULL, 0, fmt, ap);
    va_end(ap);
    if (needed < 0) {
        return NULL;
    }
    char *out = calloc(1, (size_t)needed + 1);
    if (!out) {
        return NULL;
    }
    va_start(ap, fmt);
    vsnprintf(out, (size_t)needed + 1, fmt, ap);
    va_end(ap);
    return out;
}

static bool parse_control_url(const char *url, char *host, size_t host_len, int *port) {
    const char *scheme = "http://";
    size_t scheme_len = strlen(scheme);
    if (strncmp(url, scheme, scheme_len) != 0) {
        if (strncmp(url, "https://", 8) == 0) {
            fprintf(stderr, "forge-agent: https control plane URLs require a TLS-capable proxy; use http:// locally\n");
        }
        return false;
    }

    const char *p = url + scheme_len;
    const char *slash = strchr(p, '/');
    size_t authority_len = slash ? (size_t)(slash - p) : strlen(p);
    if (authority_len == 0 || memchr(p, '@', authority_len) || memchr(p, '?', authority_len) || memchr(p, '#', authority_len)) {
        return false;
    }

    const char *colon = memchr(p, ':', authority_len);
    size_t name_len = colon ? (size_t)(colon - p) : authority_len;
    if (name_len == 0 || name_len >= host_len) {
        return false;
    }
    for (size_t i = 0; i < name_len; i++) {
        unsigned char c = (unsigned char)p[i];
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
            continue;
        }
        return false;
    }

    memcpy(host, p, name_len);
    host[name_len] = '\0';
    if (colon) {
        const char *port_start = colon + 1;
        size_t port_len = authority_len - name_len - 1;
        if (port_len == 0 || port_len > 5) {
            return false;
        }
        int parsed_port = 0;
        for (size_t i = 0; i < port_len; i++) {
            unsigned char c = (unsigned char)port_start[i];
            if (c < '0' || c > '9') {
                return false;
            }
            parsed_port = parsed_port * 10 + (int)(c - '0');
        }
        if (parsed_port <= 0 || parsed_port > 65535) {
            return false;
        }
        *port = parsed_port;
    } else {
        *port = 80;
    }
    return true;
}

static bool path_has_traversal(const char *path) {
    const char *p = path;
    while (*p) {
        while (*p == '/') {
            p++;
        }
        const char *start = p;
        while (*p && *p != '/') {
            p++;
        }
        size_t len = (size_t)(p - start);
        if (len == 2 && start[0] == '.' && start[1] == '.') {
            return true;
        }
    }
    return false;
}

static bool path_under_base(const char *path, const char *base) {
    if (!path || !base || path[0] != '/' || base[0] != '/' || path_has_traversal(path) || path_has_traversal(base)) {
        return false;
    }
    size_t base_len = strlen(base);
    while (base_len > 1 && base[base_len - 1] == '/') {
        base_len--;
    }
    return strncmp(path, base, base_len) == 0 && (path[base_len] == '\0' || path[base_len] == '/');
}

static bool safe_repo_part(const char *value, size_t len) {
    if (len == 0 || value[0] == '.' || value[0] == '-') {
        return false;
    }
    for (size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)value[i];
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
            continue;
        }
        return false;
    }
    return true;
}

static bool safe_github_repo_url(const char *value) {
    const char *prefix = "https://github.com/";
    size_t prefix_len = strlen(prefix);
    size_t len = strlen(value);
    if (memchr(value, '@', len) || strncmp(value, prefix, prefix_len) != 0 || len <= prefix_len + 4 || strcmp(value + len - 4, ".git") != 0) {
        return false;
    }
    const char *repo = value + prefix_len;
    size_t repo_len = len - prefix_len - 4;
    const char *slash = memchr(repo, '/', repo_len);
    if (!slash || memchr(slash + 1, '/', repo_len - (size_t)(slash - repo) - 1)) {
        return false;
    }
    return safe_repo_part(repo, (size_t)(slash - repo)) && safe_repo_part(slash + 1, repo_len - (size_t)(slash - repo) - 1);
}

static bool safe_repo_full_name(const char *value) {
    size_t len = strlen(value);
    const char *slash = strchr(value, '/');
    if (!slash || strchr(slash + 1, '/')) {
        return false;
    }
    return safe_repo_part(value, (size_t)(slash - value)) && safe_repo_part(slash + 1, len - (size_t)(slash - value) - 1);
}

static bool safe_repo_url(const char *value) {
    if (safe_github_repo_url(value)) {
        return true;
    }
    /* Local repo paths are only allowed for tests/dev flows and must stay under /tmp. */
    return path_under_base(value, "/tmp");
}

static const char *validated_runner_path(const char *path) {
    if (strcmp(path, "/usr/local/bin/forge-build-runner") == 0) {
        return "/usr/local/bin/forge-build-runner";
    }
    if (strcmp(path, "./bin/forge-build-runner") == 0) {
        return "./bin/forge-build-runner";
    }
    return NULL;
}

static bool task_security_valid(const struct agent_config *cfg, const struct task *task) {
    /*
     * The control plane is trusted, but the agent still validates task paths and
     * repo identifiers before touching the filesystem or running git.
     */
    return path_under_base(task->workdir, cfg->app_root) &&
           safe_repo_url(task->repo_url) &&
           (!task->repo_full_name[0] || safe_repo_full_name(task->repo_full_name)) &&
           (!task->commit_sha[0] || is_commit_sha(task->commit_sha));
}

static int connect_tcp(const char *host, int port) {
    char port_text[16];
    snprintf(port_text, sizeof(port_text), "%d", port);
    struct addrinfo hints;
    memset(&hints, 0, sizeof(hints));
    hints.ai_socktype = SOCK_STREAM;
    hints.ai_family = AF_UNSPEC;
    struct addrinfo *result = NULL;
    if (getaddrinfo(host, port_text, &hints, &result) != 0) {
        return -1;
    }
    int fd = -1;
    for (struct addrinfo *rp = result; rp; rp = rp->ai_next) {
        fd = socket(rp->ai_family, rp->ai_socktype | SOCK_CLOEXEC, rp->ai_protocol);
        if (fd < 0) {
            continue;
        }
        if (connect(fd, rp->ai_addr, rp->ai_addrlen) == 0) {
            break;
        }
        close(fd);
        fd = -1;
    }
    freeaddrinfo(result);
    if (fd >= 0) {
        struct timeval timeout = {.tv_sec = 30, .tv_usec = 0};
        if (setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)) < 0 ||
            setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout)) < 0) {
            close(fd);
            return -1;
        }
    }
    return fd;
}

static int append_buffer(char **buffer, size_t *len, size_t *cap, const char *data, size_t data_len) {
    if (*len + data_len + 1 > *cap) {
        size_t next = *cap ? *cap * 2 : 8192;
        while (*len + data_len + 1 > next) {
            next *= 2;
        }
        char *resized = realloc(*buffer, next);
        if (!resized) {
            return -1;
        }
        *buffer = resized;
        *cap = next;
    }
    memcpy(*buffer + *len, data, data_len);
    *len += data_len;
    (*buffer)[*len] = '\0';
    return 0;
}

static int http_request(const struct agent_config *cfg, const char *method, const char *path, const char *body, struct http_response *response) {
    memset(response, 0, sizeof(*response));
    char host[256];
    int port = 0;
    if (!parse_control_url(cfg->control_url, host, sizeof(host), &port)) {
        return -1;
    }
    int fd = connect_tcp(host, port);
    if (fd < 0) {
        return -1;
    }
    size_t body_len = body ? strlen(body) : 0;
    char header[2048];
    int header_len = snprintf(header, sizeof(header),
                              "%s %s HTTP/1.1\r\n"
                              "Host: %s\r\n"
                              "User-Agent: forge-agent/0.1\r\n"
                              "Connection: close\r\n"
                              "Content-Type: application/json\r\n"
                              "Content-Length: %zu\r\n"
                              "%s%s%s"
                              "\r\n",
                              method,
                              path,
                              host,
                              body_len,
                              cfg->token[0] ? "Authorization: Bearer " : "",
                              cfg->token[0] ? cfg->token : "",
                              cfg->token[0] ? "\r\n" : "");
    if (header_len < 0 || header_len >= (int)sizeof(header)) {
        close(fd);
        return -1;
    }
    if (write(fd, header, (size_t)header_len) != header_len) {
        close(fd);
        return -1;
    }
    if (body_len && write(fd, body, body_len) != (ssize_t)body_len) {
        close(fd);
        return -1;
    }

    char *raw = NULL;
    size_t len = 0;
    size_t cap = 0;
    char chunk[READ_CHUNK];
    for (;;) {
        ssize_t n = read(fd, chunk, sizeof(chunk));
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            free(raw);
            close(fd);
            return -1;
        }
        if (n == 0) {
            break;
        }
        if (append_buffer(&raw, &len, &cap, chunk, (size_t)n) < 0) {
            free(raw);
            close(fd);
            return -1;
        }
    }
    close(fd);
    if (!raw) {
        raw = calloc(1, 1);
    }

    int status = 0;
    sscanf(raw, "HTTP/%*s %d", &status);
    char *body_start = strstr(raw, "\r\n\r\n");
    if (body_start) {
        body_start += 4;
        response->body = strdup(body_start);
    } else {
        response->body = strdup("");
    }
    response->status = status;
    free(raw);
    return 0;
}

static void http_response_free(struct http_response *response) {
    if (response->body) {
        secure_zero(response->body, strlen(response->body));
    }
    free(response->body);
    response->body = NULL;
}

static bool task_json_string(const json_value_t *object, const char *key, char *out, size_t out_len) {
    return json_value_as_string(json_object_get(object, key), out, out_len);
}

static void task_json_optional_string(const json_value_t *object, const char *key, char *out, size_t out_len) {
    if (!task_json_string(object, key, out, out_len) && out_len > 0) {
        out[0] = '\0';
    }
}

static long task_json_long_default(const json_value_t *object, const char *key, long fallback) {
    long value = fallback;
    if (json_value_as_long(json_object_get(object, key), &value)) {
        return value;
    }
    return fallback;
}

static double task_json_double_default(const json_value_t *object, const char *key, double fallback) {
    double value = fallback;
    if (json_value_as_double(json_object_get(object, key), &value)) {
        return value;
    }
    return fallback;
}

static int task_json_string_array(const json_value_t *object, const char *key, char **items, int max_items) {
    const json_value_t *array = json_object_get(object, key);
    if (!array || max_items <= 0) {
        return 0;
    }
    size_t count = json_array_size(array);
    if ((size_t)max_items < count) {
        count = (size_t)max_items;
    }
    int written = 0;
    for (size_t i = 0; i < count; i++) {
        const json_value_t *item = json_array_get(array, i);
        if (!item) {
            break;
        }
        char *text = json_value_strdup(item);
        if (!text) {
            break;
        }
        items[written++] = text;
    }
    return written;
}

static int task_json_env_object(const json_value_t *object, const char *key, struct env_pair *env, int max_env) {
    const json_value_t *env_object = json_object_get(object, key);
    if (!env_object || max_env <= 0) {
        return 0;
    }
    size_t count = json_object_size(env_object);
    if ((size_t)max_env < count) {
        count = (size_t)max_env;
    }
    int written = 0;
    for (size_t i = 0; i < count; i++) {
        const char *name = json_object_key_at(env_object, i);
        const json_value_t *value = json_object_value_at(env_object, i);
        if (!name || !value) {
            continue;
        }
        char *key_copy = strdup(name);
        if (!key_copy) {
            break;
        }
        char *value_copy = json_value_strdup(value);
        if (!value_copy) {
            free(key_copy);
            break;
        }
        env[written].key = key_copy;
        env[written].value = value_copy;
        written++;
    }
    return written;
}

static void task_free(struct task *task) {
    for (int i = 0; i < task->build_command_count; i++) {
        free(task->build_commands[i]);
    }
    for (int i = 0; i < task->env_count; i++) {
        free(task->env[i].key);
        free(task->env[i].value);
    }
}

static bool parse_task(const char *json, struct task *task) {
    char *error = NULL;
    json_value_t *root = json_parse(json, &error);
    if (!root) {
        fprintf(stderr, "forge-agent: json parse failed: %s\n", error ? error : "unknown error");
        free(error);
        return false;
    }
    if (json_object_size(root) == 0) {
        free(error);
        json_value_free(root);
        return false;
    }
    memset(task, 0, sizeof(*task));
    task->id = task_json_long_default(root, "id", 0);
    task_json_optional_string(root, "request_id", task->request_id, sizeof(task->request_id));
    task->deployment_id = task_json_long_default(root, "deployment_id", 0);
    task->port = (int)task_json_long_default(root, "port", 0);
    const json_value_t *resources = json_object_get(root, "resources");
    task->memory_bytes = task_json_long_default(resources, "memory_bytes", task_json_long_default(root, "memory_bytes", 0));
    task->cpu = task_json_double_default(resources, "cpu", task_json_double_default(root, "cpu", 0.0));
    task->health_retries = (int)task_json_long_default(root, "retries", 3);
    bool ok = true;
    ok &= task_json_string(root, "type", task->type, sizeof(task->type));
    task_json_optional_string(root, "action", task->action, sizeof(task->action));
    ok &= task_json_string(root, "app_name", task->app_name, sizeof(task->app_name));
    ok &= task_json_string(root, "repo_url", task->repo_url, sizeof(task->repo_url));
    task_json_optional_string(root, "repo_full_name", task->repo_full_name, sizeof(task->repo_full_name));
    task->repo_credential_required = task_json_long_default(root, "repo_credential_required", 0) != 0;
    ok &= task_json_string(root, "commit_sha", task->commit_sha, sizeof(task->commit_sha));
    ok &= task_json_string(root, "workdir", task->workdir, sizeof(task->workdir));
    ok &= task_json_string(root, "run_command", task->run_command, sizeof(task->run_command));
    const json_value_t *health = json_object_get(root, "health");
    if (health) {
        ok &= task_json_string(health, "path", task->health_path, sizeof(task->health_path));
        ok &= task_json_string(health, "interval", task->health_interval, sizeof(task->health_interval));
        ok &= task_json_string(health, "timeout", task->health_timeout, sizeof(task->health_timeout));
        task->health_retries = (int)task_json_long_default(health, "retries", task->health_retries);
    }
    if (!task->health_path[0]) {
        snprintf(task->health_path, sizeof(task->health_path), "/");
    }
    if (!task->health_interval[0]) {
        snprintf(task->health_interval, sizeof(task->health_interval), "10s");
    }
    if (!task->health_timeout[0]) {
        snprintf(task->health_timeout, sizeof(task->health_timeout), "3s");
    }
    task->build_command_count = task_json_string_array(root, "build_commands", task->build_commands, MAX_COMMANDS);
    task->env_count = task_json_env_object(root, "env", task->env, MAX_ENV);
    if (!task->request_id[0] && task->id > 0) {
        snprintf(task->request_id, sizeof(task->request_id), "task-%ld", task->id);
    }
    json_value_free(root);
    free(error);
    return ok && task->id > 0 && task->deployment_id > 0 && task->type[0] && task->workdir[0];
}

static long read_meminfo_kb(const char *key) {
    FILE *fp = fopen("/proc/meminfo", "r");
    if (!fp) {
        return 0;
    }
    char line[256];
    long value = 0;
    while (fgets(line, sizeof(line), fp)) {
        if (strncmp(line, key, strlen(key)) == 0) {
            sscanf(line + strlen(key), ": %ld", &value);
            break;
        }
    }
    fclose(fp);
    return value;
}

static double read_load_average(void) {
    FILE *fp = fopen("/proc/loadavg", "r");
    if (!fp) {
        return 0.0;
    }
    double load = 0.0;
    if (fscanf(fp, "%lf", &load) != 1) {
        load = 0.0;
    }
    fclose(fp);
    return load;
}

static void refresh_metrics(void) {
    long total = read_meminfo_kb("MemTotal") * 1024;
    long available = read_meminfo_kb("MemAvailable") * 1024;
    pthread_mutex_lock(&metrics.mu);
    metrics.cpu_used = read_load_average();
    metrics.memory_capacity = total;
    metrics.memory_used = total > available ? total - available : 0;
    metrics.last_heartbeat = time(NULL);
    pthread_mutex_unlock(&metrics.mu);
}

static double cpu_capacity(void) {
    long cpus = sysconf(_SC_NPROCESSORS_ONLN);
    return cpus > 0 ? (double)cpus : 1.0;
}

static long memory_capacity(void) {
    long total = read_meminfo_kb("MemTotal") * 1024;
    return total > 0 ? total : 0;
}

static int post_event(const struct agent_config *cfg, long task_id, const char *request_id, const char *level, const char *message) {
    char *escaped_level = json_escape(level);
    char *escaped_message = json_escape(message);
    char *escaped_request_id = json_escape(request_id);
    char *body = request_id && request_id[0]
        ? format_json("{\"level\":\"%s\",\"message\":\"%s\",\"request_id\":\"%s\"}", escaped_level ? escaped_level : "info", escaped_message ? escaped_message : "", escaped_request_id ? escaped_request_id : "")
        : format_json("{\"level\":\"%s\",\"message\":\"%s\"}", escaped_level ? escaped_level : "info", escaped_message ? escaped_message : "");
    free(escaped_level);
    free(escaped_message);
    free(escaped_request_id);
    if (!body) {
        return -1;
    }
    char path[128];
    snprintf(path, sizeof(path), "/api/v1/tasks/%ld/events", task_id);
    struct http_response resp;
    int rc = http_request(cfg, "POST", path, body, &resp);
    free(body);
    if (rc == 0) {
        http_response_free(&resp);
    }
    return rc;
}

static int complete_task(const struct agent_config *cfg, long task_id, const char *request_id, const char *status, const char *message, pid_t pid, int port) {
    char *escaped_status = json_escape(status);
    char *escaped_message = json_escape(message);
    char *escaped_request_id = json_escape(request_id);
    char *body = request_id && request_id[0]
        ? format_json("{\"status\":\"%s\",\"message\":\"%s\",\"request_id\":\"%s\",\"pid\":%ld,\"port\":%d}",
                      escaped_status ? escaped_status : status,
                      escaped_message ? escaped_message : "",
                      escaped_request_id ? escaped_request_id : "",
                      (long)pid,
                      port)
        : format_json("{\"status\":\"%s\",\"message\":\"%s\",\"pid\":%ld,\"port\":%d}",
                      escaped_status ? escaped_status : status,
                      escaped_message ? escaped_message : "",
                      (long)pid,
                      port);
    free(escaped_status);
    free(escaped_message);
    free(escaped_request_id);
    if (!body) {
        return -1;
    }
    char path[128];
    snprintf(path, sizeof(path), "/api/v1/tasks/%ld/complete", task_id);
    struct http_response resp;
    int rc = http_request(cfg, "POST", path, body, &resp);
    free(body);
    if (rc == 0) {
        http_response_free(&resp);
    }
    return rc;
}

static char *json_format_append(char *json, const char *fmt, const char *value) {
    char *escaped = json ? json_escape(value) : NULL;
    char *next = escaped ? format_json(fmt, json, escaped) : NULL;
    if (escaped) {
        secure_zero(escaped, strlen(escaped));
    }
    if (json) {
        secure_zero(json, strlen(json));
    }
    free(escaped);
    free(json);
    return next;
}

/* Sends one request to forge-launcher and returns its parsed response, or NULL after writing a reason to error. */
static json_value_t *launcher_call(const struct agent_config *cfg, const char *request, char *error, size_t error_len) {
    size_t request_len = strlen(request);
    if (request_len > LAUNCHER_MAX_MESSAGE) {
        snprintf(error, error_len, "launcher request is too large");
        return NULL;
    }
    /* One connection per request, never inherited: a build holding a launcher connection would bypass the launcher's client check. */
    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0);
    if (fd < 0) {
        snprintf(error, error_len, "launcher socket: %s", strerror(errno));
        return NULL;
    }
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    snprintf(addr.sun_path, sizeof(addr.sun_path), "%s", cfg->launcher_socket);
    /* Longer than the launcher needs to remove the largest tree it accepts. */
    struct timeval timeout = {.tv_sec = 600, .tv_usec = 0};
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout));
    setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout));
    if (connect(fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        snprintf(error, error_len, "app isolation is unavailable, cannot reach forge-launcher: %s", strerror(errno));
        close(fd);
        return NULL;
    }
    char *buffer = malloc(LAUNCHER_MAX_MESSAGE + 1);
    ssize_t received = -1;
    if (buffer && send(fd, request, request_len, MSG_NOSIGNAL) == (ssize_t)request_len) {
        do {
            received = recv(fd, buffer, LAUNCHER_MAX_MESSAGE, 0);
        } while (received < 0 && errno == EINTR);
    }
    close(fd);
    if (received <= 0) {
        snprintf(error, error_len, "no response from forge-launcher");
        free(buffer);
        return NULL;
    }
    buffer[received] = '\0';
    json_value_t *response = json_parse(buffer, NULL);
    free(buffer);
    if (!response) {
        snprintf(error, error_len, "invalid response from forge-launcher");
        return NULL;
    }
    if (json_object_get(response, "error")) {
        char reason[256] = "";
        json_value_as_string(json_object_get(response, "error"), reason, sizeof(reason));
        snprintf(error, error_len, "forge-launcher: %s", reason[0] ? reason : "request refused");
        json_value_free(response);
        return NULL;
    }
    return response;
}

/* The control plane names deployment directories APP_ROOT/<app>/<deployment id>; anything else is refused. */
static bool launcher_app_name(const struct agent_config *cfg, const struct task *task, char *name, size_t name_len) {
    size_t root_len = strlen(cfg->app_root);
    if (strncmp(task->workdir, cfg->app_root, root_len) != 0 || task->workdir[root_len] != '/') {
        return false;
    }
    const char *start = task->workdir + root_len + 1;
    const char *slash = strchr(start, '/');
    char id[32];
    snprintf(id, sizeof(id), "%ld", task->deployment_id);
    if (!slash || slash == start || (size_t)(slash - start) >= name_len || strcmp(slash + 1, id) != 0) {
        return false;
    }
    memcpy(name, start, (size_t)(slash - start));
    name[slash - start] = '\0';
    return true;
}

/* Runs a launcher operation that takes a deployment and, optionally, a commit. */
static json_value_t *launcher_operation(const struct agent_config *cfg, const struct task *task, const char *operation, const char *commit, char *error, size_t error_len) {
    char name[256];
    if (!launcher_app_name(cfg, task, name, sizeof(name))) {
        snprintf(error, error_len, "unexpected deployment directory");
        return NULL;
    }
    char *escaped = json_escape(name);
    char *request = escaped ? format_json("{\"%s\":{\"target\":{\"app\":\"%s\",\"deployment\":%ld}%s%s%s}}",
                                          operation, escaped, task->deployment_id,
                                          commit ? ",\"commit\":\"" : "", commit ? commit : "", commit ? "\"" : "") : NULL;
    free(escaped);
    if (!request) {
        snprintf(error, error_len, "out of memory");
        return NULL;
    }
    json_value_t *response = launcher_call(cfg, request, error, error_len);
    free(request);
    return response;
}

static bool launcher_simple(const struct agent_config *cfg, const struct task *task, const char *operation, const char *commit, char *error, size_t error_len) {
    json_value_t *response = launcher_operation(cfg, task, operation, commit, error, error_len);
    if (!response) {
        return false;
    }
    json_value_free(response);
    return true;
}

static long launcher_run(const struct agent_config *cfg, const struct task *task, char *error, size_t error_len) {
    char name[256];
    if (!launcher_app_name(cfg, task, name, sizeof(name))) {
        snprintf(error, error_len, "unexpected deployment directory");
        return -1;
    }
    char *json = strdup("{\"run\":{\"target\":{\"app\":\"");
    json = json_format_append(json, "%s%s", name);
    char numbers[512];
    snprintf(numbers, sizeof(numbers), "\",\"deployment\":%ld},\"port\":%d,\"memory_bytes\":%ld,\"cpu\":%.3f,\"task_id\":%ld,\"commit\":\"",
             task->deployment_id, task->port, task->memory_bytes, task->cpu > 0 ? task->cpu : 1.0, task->id);
    if (json) {
        char *next = format_json("%s%s", json, numbers);
        free(json);
        json = next;
    }
    json = json_format_append(json, "%s%s", task->commit_sha);
    json = json_format_append(json, "%s\",\"request_id\":\"%s", task->request_id);
    json = json_format_append(json, "%s\",\"command\":\"%s\",\"env\":{", task->run_command);
    for (int i = 0; i < task->env_count; i++) {
        json = json_format_append(json, i ? "%s,\"%s\":" : "%s\"%s\":", task->env[i].key);
        json = json_format_append(json, "%s\"%s\"", task->env[i].value);
    }
    json = json_format_append(json, "%s}}}%s", "");
    if (!json) {
        snprintf(error, error_len, "out of memory");
        return -1;
    }
    json_value_t *response = launcher_call(cfg, json, error, error_len);
    secure_zero(json, strlen(json));
    free(json);
    if (!response) {
        return -1;
    }
    long pid = task_json_long_default(response, "pid", 0);
    json_value_free(response);
    return pid;
}

/* Reports whether the launched process itself is alive; an open port alone may belong to another process. */
static bool launcher_app_running(const struct agent_config *cfg, const struct task *task, char *error, size_t error_len) {
    json_value_t *response = launcher_operation(cfg, task, "status", NULL, error, error_len);
    if (!response) {
        return false;
    }
    char state[32] = "";
    json_value_as_string(json_object_get(response, "state"), state, sizeof(state));
    bool running_now = strcmp(state, "running") == 0;
    if (strcmp(state, "exited") == 0) {
        bool oom = task_json_long_default(response, "oom_killed", 0) != 0;
        snprintf(error, error_len, "app exited with status %ld%s", task_json_long_default(response, "exit_code", -1),
                 oom ? " after exceeding its memory limit" : "");
    } else if (!running_now) {
        snprintf(error, error_len, "app is not running");
    }
    json_value_free(response);
    return running_now;
}

/* Forwards up to max_chunks of buffered app output. Returns false when nothing was left. */
static bool forward_app_logs(const struct agent_config *cfg, int max_chunks) {
    for (int i = 0; i < max_chunks; i++) {
        char error[320];
        json_value_t *response = launcher_call(cfg, "{\"logs\":{}}", error, sizeof(error));
        if (!response) {
            return false;
        }
        pthread_mutex_lock(&metrics.mu);
        metrics.running_processes = (int)task_json_long_default(response, "running", 0);
        pthread_mutex_unlock(&metrics.mu);
        char *data = json_value_strdup(json_object_get(response, "data"));
        if (!data) {
            json_value_free(response);
            return false;
        }
        long task_id = task_json_long_default(response, "task_id", 0);
        long dropped = task_json_long_default(response, "dropped", 0);
        char request_id[257] = "";
        json_value_as_string(json_object_get(response, "request_id"), request_id, sizeof(request_id));
        json_value_free(response);
        if (dropped > 0) {
            char notice[96];
            snprintf(notice, sizeof(notice), "%ld bytes of app output were dropped", dropped);
            post_event(cfg, task_id, request_id, "warning", notice);
        }
        post_event(cfg, task_id, request_id, "info", data);
        free(data);
    }
    return true;
}

/* Polls the launcher for output. The launcher buffers and drops on its own, so a slow control plane never blocks an app. */
static void *app_log_thread(void *arg) {
    const struct agent_config *cfg = arg;
    while (running) {
        if (!forward_app_logs(cfg, 64)) {
            sleep_millis(500);
        }
    }
    return NULL;
}

// Runs a controlled child command, captures its output, and streams that output back to the control plane as task events.
static int run_capture(const struct agent_config *cfg, long task_id, const char *request_id, enum capture_program program, char *const argv[], const char *cwd, int timeout_seconds, const char *const child_env[]) {
    /* The child gets exactly these variables; the agent's own environment holds the agent token. */
    char *envp[MAX_CHILD_ENV + 1];
    int env_count = 0;
    envp[env_count++] = CHILD_PATH;
    envp[env_count++] = "LANG=C.UTF-8";
    for (size_t i = 0; child_env && child_env[i] && env_count < MAX_CHILD_ENV; i++) {
        envp[env_count++] = (char *)child_env[i];
    }
    envp[env_count] = NULL;
    int pipefd[2];
    if (pipe2(pipefd, O_CLOEXEC) < 0) {
        return 127;
    }
    pid_t pid = fork();
    if (pid < 0) {
        close(pipefd[0]);
        close(pipefd[1]);
        return 127;
    }
    if (pid == 0) {
        close(pipefd[0]);
        dup2(pipefd[1], STDOUT_FILENO);
        dup2(pipefd[1], STDERR_FILENO);
        close_range(3, ~0U, 0);
        signal(SIGPIPE, SIG_DFL);
        if (cwd && cwd[0]) {
            if (chdir(cwd) < 0) {
                fprintf(stderr, "chdir(%s): %s\n", cwd, strerror(errno));
                _exit(127);
            }
        }
        if (program == CAPTURE_GIT) {
            execve("/usr/bin/git", argv, envp);
            fprintf(stderr, "execve(git): %s\n", strerror(errno));
        } else if (program == CAPTURE_RUNNER) {
            const char *runner_path = validated_runner_path(cfg->runner_path);
            if (runner_path) {
                execve(runner_path, argv, envp);
                fprintf(stderr, "execve(%s): %s\n", runner_path, strerror(errno));
            } else {
                fprintf(stderr, "forge-agent: invalid runner path\n");
            }
        } else {
            fprintf(stderr, "forge-agent: invalid capture program\n");
        }
        _exit(127);
    }
    close(pipefd[1]);
    char buffer[READ_CHUNK + 1];
    bool timed_out = false;
    struct timespec start;
    if (timeout_seconds > 0) {
        clock_gettime(CLOCK_MONOTONIC, &start);
    }
    while (true) {
        if (timeout_seconds > 0 && !timed_out) {
            struct timespec now;
            clock_gettime(CLOCK_MONOTONIC, &now);
            long elapsed_ms = (now.tv_sec - start.tv_sec) * 1000L + (now.tv_nsec - start.tv_nsec) / 1000000L;
            long deadline_ms = (long)timeout_seconds * 1000L;
            if (elapsed_ms >= deadline_ms) {
                timed_out = true;
                kill(pid, SIGTERM);
            }
        }

        int wait_ms = 1000;
        if (timeout_seconds > 0 && !timed_out) {
            struct timespec now;
            clock_gettime(CLOCK_MONOTONIC, &now);
            long elapsed_ms = (now.tv_sec - start.tv_sec) * 1000L + (now.tv_nsec - start.tv_nsec) / 1000000L;
            long remaining_ms = (long)timeout_seconds * 1000L - elapsed_ms;
            if (remaining_ms < wait_ms) {
                wait_ms = (int)remaining_ms;
            }
            if (wait_ms < 1) {
                wait_ms = 1;
            }
        }

        struct pollfd pfd = {.fd = pipefd[0], .events = POLLIN | POLLHUP};
        int pr = poll(&pfd, 1, wait_ms);
        if (pr < 0) {
            if (errno == EINTR) {
                continue;
            }
            break;
        }
        if (pr == 0) {
            continue;
        }
        ssize_t n = read(pipefd[0], buffer, READ_CHUNK);
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            break;
        }
        if (n == 0) {
            break;
        }
        buffer[n] = '\0';
        fputs(buffer, stdout);
        post_event(cfg, task_id, request_id, "info", buffer);
    }
    close(pipefd[0]);
    int status = 0;
    if (timed_out) {
        struct timespec grace_start;
        clock_gettime(CLOCK_MONOTONIC, &grace_start);
        while (true) {
            pid_t waited = waitpid(pid, &status, WNOHANG);
            if (waited == pid || (waited < 0 && errno == ECHILD)) {
                break;
            }
            struct timespec now;
            clock_gettime(CLOCK_MONOTONIC, &now);
            long elapsed_ms = (now.tv_sec - grace_start.tv_sec) * 1000L + (now.tv_nsec - grace_start.tv_nsec) / 1000000L;
            if (elapsed_ms >= 5000) {
                kill(pid, SIGKILL);
                break;
            }
            sleep_millis(100);
        }
    }
    while (waitpid(pid, &status, 0) < 0 && errno == EINTR) {
    }
    if (timed_out) {
        return 124;
    }
    if (WIFEXITED(status)) {
        return WEXITSTATUS(status);
    }
    if (WIFSIGNALED(status)) {
        return 128 + WTERMSIG(status);
    }
    return 127;
}

static void join_path(char *out, size_t out_len, const char *a, const char *b) {
    snprintf(out, out_len, "%s/%s", a, b);
}

static bool is_commit_sha(const char *value) {
    size_t len = strlen(value);
    if (len != 40 && len != 64) {
        return false;
    }
    for (size_t i = 0; i < len; i++) {
        if (!isxdigit((unsigned char)value[i])) {
            return false;
        }
    }
    return true;
}

static void repo_credential_clear(struct repo_credential *credential) {
    if (credential) {
        secure_zero(credential, sizeof(*credential));
    }
}

static bool parse_repo_credential(const char *json, struct repo_credential *credential) {
    char *error = NULL;
    json_value_t *root = json_parse(json, &error);
    if (!root) {
        free(error);
        return false;
    }
    memset(credential, 0, sizeof(*credential));
    bool ok = json_value_as_string(json_object_get(root, "username"), credential->username, sizeof(credential->username)) &&
              json_value_as_string(json_object_get(root, "password"), credential->password, sizeof(credential->password));
    credential->has_credential = ok;
    json_value_free(root);
    free(error);
    return ok;
}

static int fetch_repo_credential(const struct agent_config *cfg, const struct task *task, struct repo_credential *credential) {
    /*
     * Repo tokens are fetched just-in-time and only for the task currently
     * claimed by this agent. They are not stored on disk by the worker.
     */
    memset(credential, 0, sizeof(*credential));
    if (!safe_github_repo_url(task->repo_url)) {
        return 0;
    }
    char path[512];
    int n = snprintf(path, sizeof(path), "/api/v1/agents/%s/tasks/%ld/repo-credential", cfg->agent_id, task->id);
    if (n < 0 || n >= (int)sizeof(path)) {
        return -1;
    }
    struct http_response resp;
    int rc = http_request(cfg, "POST", path, NULL, &resp);
    if (rc != 0) {
        return -1;
    }
    if (resp.status == 404) {
        http_response_free(&resp);
        return 0;
    }
    if (resp.status < 200 || resp.status >= 300 || !resp.body || !parse_repo_credential(resp.body, credential)) {
        http_response_free(&resp);
        return -1;
    }
    http_response_free(&resp);
    return 0;
}

static int write_all_fd(int fd, const char *value) {
    size_t len = strlen(value);
    size_t written = 0;
    while (written < len) {
        ssize_t n = write(fd, value + written, len - written);
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            return -1;
        }
        written += (size_t)n;
    }
    return 0;
}

static int write_askpass_helper(char *path, size_t path_len) {
    char tmpl[] = "/tmp/forge-agent-askpass-XXXXXX";
    int fd = mkstemp(tmpl);
    if (fd < 0) {
        return -1;
    }
    const char *script =
        "#!/bin/sh\n"
        "case \"$1\" in\n"
        "  *Username*) printf '%s' \"${GIT_USERNAME:-x-token-auth}\" ;;\n"
        "  *) printf '%s' \"$GIT_PASSWORD\" ;;\n"
        "esac\n";
    int rc = write_all_fd(fd, script);
    int saved_errno = errno;
    if (fchmod(fd, 0700) < 0 && rc == 0) {
        rc = -1;
        saved_errno = errno;
    }
    close(fd);
    if (rc != 0) {
        unlink(tmpl);
        errno = saved_errno;
        return -1;
    }
    if (snprintf(path, path_len, "%s", tmpl) >= (int)path_len) {
        unlink(tmpl);
        errno = ENAMETOOLONG;
        return -1;
    }
    return 0;
}

/* Runs git without any user or system configuration, so nothing a build left behind can change what git executes. */
static int run_git(const struct agent_config *cfg, const struct task *task, char *const argv[], const struct repo_credential *credential) {
    const char *child_env[MAX_CHILD_ENV] = {
        "HOME=/nonexistent",
        "GIT_CONFIG_GLOBAL=/dev/null",
        "GIT_CONFIG_NOSYSTEM=1",
        "GIT_TERMINAL_PROMPT=0",
    };
    if (!credential || !credential->has_credential) {
        return run_capture(cfg, task->id, task->request_id, CAPTURE_GIT, argv, NULL, 0, child_env);
    }
    /* GIT_ASKPASS keeps credentials out of git command arguments, which other processes can read. */
    char askpass_path[128];
    if (write_askpass_helper(askpass_path, sizeof(askpass_path)) != 0) {
        post_event(cfg, task->id, task->request_id, "error", "credential helper setup failed");
        return 1;
    }
    char askpass_env[192];
    char username_env[192];
    char password_env[1200];
    snprintf(askpass_env, sizeof(askpass_env), "GIT_ASKPASS=%s", askpass_path);
    snprintf(username_env, sizeof(username_env), "GIT_USERNAME=%s", credential->username);
    snprintf(password_env, sizeof(password_env), "GIT_PASSWORD=%s", credential->password);
    child_env[4] = askpass_env;
    child_env[5] = username_env;
    child_env[6] = password_env;
    int code = run_capture(cfg, task->id, task->request_id, CAPTURE_GIT, argv, NULL, 0, child_env);
    secure_zero(password_env, sizeof(password_env));
    unlink(askpass_path);
    return code;
}

/* Runs a git command that needs the network, retrying once with a credential when an anonymous attempt fails. */
static int run_git_remote(const struct agent_config *cfg, const struct task *task, char *const argv[], struct repo_credential *credential) {
    int code = run_git(cfg, task, argv, credential);
    if (code != 0 && !credential->has_credential && safe_github_repo_url(task->repo_url) &&
        fetch_repo_credential(cfg, task, credential) == 0 && credential->has_credential) {
        code = run_git(cfg, task, argv, credential);
    }
    return code;
}

/* Clones and checks out the requested commit. Only valid on the empty tree that `prepare` created: git must never run where a build ran before. */
static int checkout_repo(const struct agent_config *cfg, const struct task *task, char *src) {
    struct repo_credential credential;
    memset(&credential, 0, sizeof(credential));
    if (task->repo_credential_required && (fetch_repo_credential(cfg, task, &credential) != 0 || !credential.has_credential)) {
        post_event(cfg, task->id, task->request_id, "error", "repository credential unavailable");
        repo_credential_clear(&credential);
        return 1;
    }
    char *clone_argv[] = {"git", "clone", "--depth=1", "--no-checkout", (char *)task->repo_url, src, NULL};
    char *fetch_argv[] = {"git", "-C", src, "fetch", "--depth=1", "origin", (char *)task->commit_sha, NULL};
    char *checkout_argv[] = {"git", "-C", src, "checkout", "--detach", (char *)task->commit_sha, NULL};
    int code = run_git_remote(cfg, task, clone_argv, &credential);
    if (code == 0 && run_git(cfg, task, checkout_argv, NULL) != 0) {
        /* The commit is not the branch tip, so it is missing from the shallow clone. */
        code = run_git_remote(cfg, task, fetch_argv, &credential);
        if (code == 0) {
            code = run_git(cfg, task, checkout_argv, NULL);
        }
    }
    repo_credential_clear(&credential);
    return code;
}

/* Runs every build command and returns NULL, or the reason the build failed. */
static const char *run_build_commands(const struct agent_config *cfg, const struct task *task, char *src) {
    char home[640];
    char memory[64];
    char cpu_quota[64];
    snprintf(home, sizeof(home), "HOME=%s/home", task->workdir);
    const char *child_env[] = {home, NULL};
    snprintf(memory, sizeof(memory), "%ld", task->memory_bytes);
    long quota = (long)(task->cpu * 100000.0);
    snprintf(cpu_quota, sizeof(cpu_quota), "%ld", quota > 0 ? quota : 100000);

    for (int i = 0; i < task->build_command_count; i++) {
        /* Each build command gets its own short-lived cgroup name for accounting and cleanup. */
        char cgroup[128];
        snprintf(cgroup, sizeof(cgroup), "build-%ld-%d", task->id, i);
        post_event(cfg, task->id, task->request_id, "info", task->build_commands[i]);
        char *argv[] = {(char *)cfg->runner_path, "--require-isolation", "--workdir", src, "--cgroup", cgroup,
                        "--memory-bytes", memory, "--cpu-quota", cpu_quota, "--", "/bin/sh", "-lc", task->build_commands[i], NULL};
        int code = run_capture(cfg, task->id, task->request_id, CAPTURE_RUNNER, argv, NULL, cfg->build_timeout_seconds, child_env);
        if (code != 0) {
            return code == 124 ? "build command timed out" : "build command failed";
        }
    }
    return NULL;
}

static int run_build_task(const struct agent_config *cfg, const struct task *task) {
    char error[320] = "";
    if (!task->commit_sha[0]) {
        complete_task(cfg, task->id, task->request_id, "failed", "task has no commit sha", 0, 0);
        return 1;
    }
    json_value_t *prepared = launcher_operation(cfg, task, "prepare", NULL, error, sizeof(error));
    if (!prepared) {
        complete_task(cfg, task->id, task->request_id, "failed", error, 0, 0);
        return 1;
    }
    char path[sizeof(task->workdir)] = "";
    json_value_as_string(json_object_get(prepared, "path"), path, sizeof(path));
    json_value_free(prepared);
    if (strcmp(path, task->workdir) != 0) {
        complete_task(cfg, task->id, task->request_id, "failed", "control plane and launcher use different app roots", 0, 0);
        return 1;
    }
    char src[768];
    join_path(src, sizeof(src), task->workdir, "src");
    const char *failure = checkout_repo(cfg, task, src) != 0 ? "repository checkout failed" : run_build_commands(cfg, task, src);
    /* The tree leaves the build UID before success is reported, so no later build can change it. */
    if (!failure && !launcher_simple(cfg, task, "handoff", task->commit_sha, error, sizeof(error))) {
        failure = error;
    }
    if (failure) {
        char cleanup_error[320];
        if (!launcher_simple(cfg, task, "stop", NULL, cleanup_error, sizeof(cleanup_error))) {
            fprintf(stderr, "forge-agent: cannot remove failed build %ld: %s\n", task->deployment_id, cleanup_error);
        }
        complete_task(cfg, task->id, task->request_id, "failed", failure, 0, 0);
        return 1;
    }
    complete_task(cfg, task->id, task->request_id, "succeeded", "build completed", 0, 0);
    return 0;
}

static void sleep_millis(long ms) {
    struct timespec ts;
    ts.tv_sec = ms / 1000;
    ts.tv_nsec = (ms % 1000) * 1000000L;
    while (nanosleep(&ts, &ts) < 0 && errno == EINTR) {
    }
}

static int duration_seconds(const char *value, int fallback) {
    if (!value || !value[0]) {
        return fallback;
    }
    char *end = NULL;
    long n = strtol(value, &end, 10);
    if (n <= 0) {
        return fallback;
    }
    if (end && strcmp(end, "ms") == 0) {
        return (int)((n + 999) / 1000);
    }
    return (int)n;
}

static bool health_check_once(int port, const char *path) {
    int fd = connect_tcp("127.0.0.1", port);
    if (fd < 0) {
        return false;
    }
    char req[512];
    snprintf(req, sizeof(req), "GET %s HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n", path);
    if (write(fd, req, strlen(req)) < 0) {
        close(fd);
        return false;
    }
    char response[128] = {0};
    if (read(fd, response, sizeof(response) - 1) < 0) {
        close(fd);
        return false;
    }
    close(fd);
    int status = 0;
    sscanf(response, "HTTP/%*s %d", &status);
    return status >= 200 && status < 400;
}

static int run_app_task(const struct agent_config *cfg, const struct task *task) {
    char error[320] = "health checks failed";
    long pid = launcher_run(cfg, task, error, sizeof(error));
    int interval = duration_seconds(task->health_interval, 10);
    int retries = task->health_retries > 0 ? task->health_retries : 3;
    for (int i = 0; pid > 0 && i < retries; i++) {
        sleep((unsigned int)interval);
        if (!launcher_app_running(cfg, task, error, sizeof(error))) {
            break;
        }
        /* Checked again after the probe: if the app died meanwhile, something else answered on its port. */
        if (health_check_once(task->port, task->health_path) && launcher_app_running(cfg, task, error, sizeof(error))) {
            complete_task(cfg, task->id, task->request_id, "succeeded", "health checks passed", pid, task->port);
            return 0;
        }
    }
    /* Also after a failed start: without an answer the app may be running. `stop` discards buffered output, which is what explains the failure. */
    forward_app_logs(cfg, 64);
    char stop_error[320];
    if (!launcher_simple(cfg, task, "stop", NULL, stop_error, sizeof(stop_error))) {
        post_event(cfg, task->id, task->request_id, "error", stop_error);
    }
    complete_task(cfg, task->id, task->request_id, "failed", error, pid > 0 ? pid : 0, task->port);
    return 1;
}

static int register_agent(const struct agent_config *cfg) {
    char hostname[128] = {0};
    gethostname(hostname, sizeof(hostname) - 1);
    refresh_metrics();
    long mem = memory_capacity();
    double cpus = cpu_capacity();
    char *id = json_escape(cfg->agent_id);
    char *host = json_escape(hostname);
    char *address = json_escape(cfg->advertised_address);
    const char *body_format = "{\"id\":\"%s\",\"hostname\":\"%s\",\"address\":\"%s\","
                              "\"cpu_capacity\":%.2f,\"memory_capacity\":%ld,\"cpu_used\":0,\"memory_used\":0}";
    char *body = format_json(body_format,
                             id ? id : cfg->agent_id,
                             host ? host : hostname,
                             address ? address : "",
                             cpus,
                             mem);
    free(id);
    free(host);
    free(address);
    if (!body) {
        return -1;
    }
    struct http_response resp;
    int rc = http_request(cfg, "POST", "/api/v1/agents/register", body, &resp);
    free(body);
    if (rc == 0) {
        rc = resp.status >= 200 && resp.status < 300 ? 0 : -1;
        http_response_free(&resp);
    }
    return rc;
}

static int heartbeat(const struct agent_config *cfg) {
    refresh_metrics();
    pthread_mutex_lock(&metrics.mu);
    double cpu_used = metrics.cpu_used;
    long memory_used = metrics.memory_used;
    pthread_mutex_unlock(&metrics.mu);
    char *address = json_escape(cfg->advertised_address);
    char *body = format_json("{\"address\":\"%s\",\"cpu_used\":%.2f,\"memory_used\":%ld}",
                             address ? address : "",
                             cpu_used,
                             memory_used);
    free(address);
    if (!body) {
        return -1;
    }
    char path[256];
    snprintf(path, sizeof(path), "/api/v1/agents/%s/heartbeat", cfg->agent_id);
    struct http_response resp;
    int rc = http_request(cfg, "POST", path, body, &resp);
    free(body);
    if (rc == 0) {
        http_response_free(&resp);
    }
    return rc;
}

// Validates and dispatches one control-plane task into the build, run, or stop execution paths.
static void handle_task(const struct agent_config *cfg, const char *json) {
    struct task task;
    if (!parse_task(json, &task)) {
        fprintf(stderr, "forge-agent: could not parse task: %s\n", json);
        return;
    }
    if (!task_security_valid(cfg, &task)) {
        complete_task(cfg, task.id, task.request_id, "failed", "task failed security validation", 0, 0);
        task_free(&task);
        return;
    }
    if (strcmp(task.action, "stop") == 0) {
        run_stop_task(cfg, &task);
    } else if (strcmp(task.type, "build") == 0) {
        run_build_task(cfg, &task);
    } else if (strcmp(task.type, "run") == 0) {
        run_app_task(cfg, &task);
    } else {
        complete_task(cfg, task.id, task.request_id, "failed", "unknown task type", 0, 0);
    }
    task_free(&task);
}

static int run_stop_task(const struct agent_config *cfg, const struct task *task) {
    char error[320];
    if (!launcher_simple(cfg, task, "stop", NULL, error, sizeof(error))) {
        complete_task(cfg, task->id, task->request_id, "failed", error, 0, 0);
        return 1;
    }
    complete_task(cfg, task->id, task->request_id, "succeeded", "deployment stopped", 0, 0);
    return 0;
}

static void *metrics_server_thread(void *arg) {
    /*
     * Metrics are served over a Unix socket. forge-exporter is responsible for
     * exposing them as TCP HTTP for Prometheus to scrape.
     */
    struct agent_config *cfg = (struct agent_config *)arg;
    int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) {
        perror("forge-agent metrics socket");
        return NULL;
    }
    unlink(cfg->metrics_socket);
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    if (strlen(cfg->metrics_socket) >= sizeof(addr.sun_path)) {
        fprintf(stderr, "forge-agent metrics socket path is too long: %s\n", cfg->metrics_socket);
        close(fd);
        return NULL;
    }
    strncpy(addr.sun_path, cfg->metrics_socket, sizeof(addr.sun_path) - 1);
    if (bind(fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        perror("forge-agent metrics bind");
        close(fd);
        return NULL;
    }
    if (chmod(cfg->metrics_socket, 0660) < 0) {
        perror("forge-agent metrics chmod");
        close(fd);
        unlink(cfg->metrics_socket);
        return NULL;
    }
    if (listen(fd, 16) < 0) {
        perror("forge-agent metrics listen");
        close(fd);
        return NULL;
    }
    while (running) {
        int client = accept4(fd, NULL, NULL, SOCK_CLOEXEC);
        if (client < 0) {
            if (errno == EINTR) {
                continue;
            }
            break;
        }
        struct timeval timeout = {.tv_sec = 1, .tv_usec = 0};
        setsockopt(client, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout));
        char request[1024];
        size_t request_len = 0;
        while (request_len < sizeof(request)) {
            ssize_t n = read(client, request + request_len, sizeof(request) - request_len);
            if (n > 0) {
                request_len += (size_t)n;
                if (request_len >= 4) {
                    for (size_t i = 0; i + 3 < request_len; i++) {
                        if (request[i] == '\r' && request[i + 1] == '\n' && request[i + 2] == '\r' && request[i + 3] == '\n') {
                            request_len = sizeof(request);
                            break;
                        }
                    }
                }
                continue;
            }
            if (n < 0 && errno == EINTR) {
                continue;
            }
            break;
        }
        pthread_mutex_lock(&metrics.mu);
        double cpu_used = metrics.cpu_used;
        long memory_used = metrics.memory_used;
        long memory_cap = metrics.memory_capacity;
        int processes = metrics.running_processes;
        time_t last = metrics.last_heartbeat;
        pthread_mutex_unlock(&metrics.mu);

        char *body = format_json(
                    "# HELP forge_agent_cpu_used Load average reported by the agent.\n"
                    "# TYPE forge_agent_cpu_used gauge\n"
                    "forge_agent_cpu_used %.2f\n"
                    "# HELP forge_agent_memory_used_bytes Memory used on the worker.\n"
                    "# TYPE forge_agent_memory_used_bytes gauge\n"
                    "forge_agent_memory_used_bytes %ld\n"
                    "# HELP forge_agent_memory_capacity_bytes Memory capacity on the worker.\n"
                    "# TYPE forge_agent_memory_capacity_bytes gauge\n"
                    "forge_agent_memory_capacity_bytes %ld\n"
                    "# HELP forge_agent_processes Running app processes launched by the agent.\n"
                    "# TYPE forge_agent_processes gauge\n"
                    "forge_agent_processes %d\n"
                    "# HELP forge_agent_last_heartbeat_seconds Last heartbeat unix timestamp.\n"
                    "# TYPE forge_agent_last_heartbeat_seconds gauge\n"
                    "forge_agent_last_heartbeat_seconds %ld\n",
                    cpu_used,
                    memory_used,
                    memory_cap,
                    processes,
                    (long)last);
        int body_len = body ? (int)strlen(body) : 0;
        char header[256];
        int header_len = snprintf(header, sizeof(header),
                                  "HTTP/1.1 200 OK\r\nContent-Type: text/plain; version=0.0.4\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
                                  body_len);
        if (write(client, header, (size_t)header_len) < 0) {
            close(client);
            continue;
        }
        if (body_len > 0) {
            if (write(client, body, (size_t)body_len) < 0) {
                free(body);
                close(client);
                continue;
            }
            free(body);
        }
        close(client);
    }
    close(fd);
    unlink(cfg->metrics_socket);
    return NULL;
}

int main(void) {
    signal(SIGINT, on_signal);
    signal(SIGTERM, on_signal);
    signal(SIGPIPE, SIG_IGN);

    struct agent_config cfg;
    load_config(&cfg);
    if (!cfg.token[0]) {
        fprintf(stderr, "forge-agent: FORGE_AGENT_TOKEN is required\n");
        return 1;
    }
    refresh_metrics();

    pthread_t metrics_thread;
    struct agent_config *metrics_cfg = calloc(1, sizeof(*metrics_cfg));
    if (metrics_cfg) {
        *metrics_cfg = cfg;
        if (pthread_create(&metrics_thread, NULL, metrics_server_thread, metrics_cfg) == 0) {
            pthread_detach(metrics_thread);
        }
    }

    pthread_t log_thread;
    if (pthread_create(&log_thread, NULL, app_log_thread, &cfg) != 0) {
        fprintf(stderr, "forge-agent: cannot start the log thread\n");
        return 1;
    }

    while (running && register_agent(&cfg) != 0) {
        fprintf(stderr, "forge-agent: registration failed; retrying\n");
        sleep(2);
    }

    while (running) {
        heartbeat(&cfg);
        char path[256];
        snprintf(path, sizeof(path), "/api/v1/agents/%s/tasks", cfg.agent_id);
        struct http_response resp;
        if (http_request(&cfg, "GET", path, NULL, &resp) == 0) {
            if (resp.status == 200 && resp.body && resp.body[0]) {
                handle_task(&cfg, resp.body);
            }
            http_response_free(&resp);
        }
        sleep((unsigned int)cfg.poll_sleep_seconds);
    }
    pthread_join(log_thread, NULL);
    return 0;
}
