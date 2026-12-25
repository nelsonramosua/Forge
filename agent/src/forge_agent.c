#define _GNU_SOURCE

/*
 * forge-agent runs on worker hosts. It polls the control plane for tasks,
 * checks out allowed repositories, asks forge-launcher to build and run them,
 * health-checks apps, and exposes worker metrics.
 */

#include <arpa/inet.h>
#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <netdb.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <sys/time.h>
#include <sys/types.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include "json_parser.h"

#define MAX_COMMANDS 32
#define MAX_ENV 64
#define READ_CHUNK 4096
#define LAUNCHER_MAX_MESSAGE (128 * 1024)
/* The control plane keeps tasks far below this. */
#define HTTP_MAX_RESPONSE (1024 * 1024)
#define HTTP_TIMEOUT_MS 30000
/* Longer than the control plane may hold a request while it waits for a task. */
#define POLL_TIMEOUT_MS 60000
/* The control plane requires an online window of at least two intervals. */
#define HEARTBEAT_INTERVAL_MS 5000
#define HEARTBEAT_TIMEOUT_MS 10000
/* What systemd leaves for a last report while the agent stops. */
#define STOPPING_TIMEOUT_MS 5000
#define CHILD_PATH "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

struct agent_config {
    char control_url[256];
    char agent_id[128];
    char token[256];
    char metrics_socket[256];
    char app_root[512];
    char launcher_socket[108];
    int poll_sleep_seconds;
    int build_timeout_seconds;
    int git_timeout_seconds;
    int min_disk_free_percent;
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
    char *run_command;
    char health_path[256];
    long health_interval_ms;
    long health_timeout_ms;
    int health_retries;
    int port;
    long memory_bytes;
    double cpu;
    long volume; /* persistent data of the app, or 0 */
    bool new_volume;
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
    long app_restarts;
    time_t last_heartbeat;
};

static int run_stop_task(const struct agent_config *cfg, const struct task *task);
static void sleep_millis(long ms);
static bool pause_millis(long ms);
static bool is_commit_sha(const char *value);
static double cpu_capacity(void);

static volatile sig_atomic_t running = 1;
/* The task being worked on, or 0. Heartbeats carry it to renew its lease. */
static atomic_long current_task;
static struct metrics_state metrics = {.mu = PTHREAD_MUTEX_INITIALIZER};
/* Held from taking a chunk of output until it was posted, which keeps the output in order. */
static pthread_mutex_t log_mutex = PTHREAD_MUTEX_INITIALIZER;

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

static int positive_env(const char *key, int fallback) {
    int value = atoi(env_or(key, ""));
    return value > 0 ? value : fallback;
}

static void load_config(struct agent_config *cfg) {
    memset(cfg, 0, sizeof(*cfg));
    snprintf(cfg->control_url, sizeof(cfg->control_url), "%s", env_or("FORGE_CONTROL_PLANE_URL", "http://127.0.0.1:8080"));
    snprintf(cfg->token, sizeof(cfg->token), "%s", env_or("FORGE_AGENT_TOKEN", ""));
    snprintf(cfg->metrics_socket, sizeof(cfg->metrics_socket), "%s", env_or("FORGE_METRICS_SOCKET", "/tmp/forge-agent-metrics.sock"));
    snprintf(cfg->app_root, sizeof(cfg->app_root), "%s", env_or("FORGE_AGENT_APP_ROOT", "/var/lib/forge-apps"));
    snprintf(cfg->launcher_socket, sizeof(cfg->launcher_socket), "%s", env_or("FORGE_LAUNCHER_SOCKET", "/run/forge-launcher/launcher.sock"));
    cfg->poll_sleep_seconds = atoi(env_or("FORGE_AGENT_POLL_SECONDS", "2"));
    if (cfg->poll_sleep_seconds <= 0) {
        cfg->poll_sleep_seconds = 2;
    }
    cfg->build_timeout_seconds = positive_env("FORGE_BUILD_TIMEOUT", 1800);
    cfg->git_timeout_seconds = positive_env("FORGE_GIT_TIMEOUT", 300);
    cfg->min_disk_free_percent = positive_env("FORGE_MIN_DISK_FREE_PERCENT", 5);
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

static long long now_millis(void) {
    struct timespec now;
    clock_gettime(CLOCK_MONOTONIC, &now);
    return now.tv_sec * 1000LL + now.tv_nsec / 1000000LL;
}

/* Waits until the descriptor is ready. Returns false at the deadline or, if stoppable, when the agent is asked to stop. */
static bool wait_ready(int fd, short events, long long deadline, bool stoppable) {
    while (!stoppable || running) {
        long long left = deadline - now_millis();
        if (left <= 0) {
            return false;
        }
        struct pollfd pfd = {.fd = fd, .events = events};
        int ready = poll(&pfd, 1, left < 500 ? (int)left : 500);
        if (ready > 0) {
            return true;
        }
        if (ready < 0 && errno != EINTR) {
            return false;
        }
    }
    return false;
}

/* Connects before the deadline. The returned socket does not block. */
static int connect_tcp(const char *host, int port, long long deadline) {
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
        fd = socket(rp->ai_family, rp->ai_socktype | SOCK_CLOEXEC | SOCK_NONBLOCK, rp->ai_protocol);
        if (fd < 0) {
            continue;
        }
        if (connect(fd, rp->ai_addr, rp->ai_addrlen) == 0) {
            break;
        }
        int failure = errno;
        socklen_t failure_len = sizeof(failure);
        if (failure == EINPROGRESS && wait_ready(fd, POLLOUT, deadline, false) &&
            getsockopt(fd, SOL_SOCKET, SO_ERROR, &failure, &failure_len) == 0 && failure == 0) {
            break;
        }
        close(fd);
        fd = -1;
    }
    freeaddrinfo(result);
    return fd;
}

static bool send_all(int fd, const char *data, size_t len, long long deadline) {
    while (len > 0) {
        ssize_t n = send(fd, data, len, MSG_NOSIGNAL);
        if (n > 0) {
            data += n;
            len -= (size_t)n;
        } else if (n < 0 && (errno == EAGAIN || errno == EINTR)) {
            if (!wait_ready(fd, POLLOUT, deadline, false)) {
                return false;
            }
        } else {
            return false;
        }
    }
    return true;
}

/* Reads until the peer closes, the buffer is full or the deadline passes. Returns the length, or -1 unless the peer closed. */
static ssize_t receive_all(int fd, char *buffer, size_t size, long long deadline, bool stoppable) {
    size_t len = 0;
    while (len < size) {
        if (!wait_ready(fd, POLLIN, deadline, stoppable && len == 0)) {
            return -1;
        }
        ssize_t n = recv(fd, buffer + len, size - len, 0);
        if (n == 0) {
            return (ssize_t)len;
        }
        if (n > 0) {
            len += (size_t)n;
        } else if (errno != EAGAIN && errno != EINTR) {
            return -1;
        }
    }
    return -1;
}

/* Splits a complete response. Refuses it unless its length proves that nothing is missing. */
static const char *parse_response(char *raw, size_t len, struct http_response *response) {
    char *end = memmem(raw, len, "\r\n\r\n", 4);
    if (!end || sscanf(raw, "HTTP/1.%*1[01] %3d", &response->status) != 1) {
        return "invalid response header";
    }
    *end = '\0';
    char *body = end + 4;
    size_t body_len = len - (size_t)(body - raw);
    const char *encoding = strcasestr(raw, "\r\nTransfer-Encoding:");
    const char *length = strcasestr(raw, "\r\nContent-Length:");
    if (encoding) {
        return "unexpected transfer encoding";
    }
    if (!length && response->status != 204) {
        return "response without a length";
    }
    if (body_len != (length ? strtoul(length + strlen("\r\nContent-Length:"), NULL, 10) : 0)) {
        return "incomplete response";
    }
    if (memchr(body, '\0', body_len)) {
        return "response contains a zero byte";
    }
    response->body = strndup(body, body_len);
    return response->body ? NULL : "out of memory";
}

/* Sends one request. Returns 0 only after a complete response. HTTP/1.0 keeps the server from sending chunks. */
static int http_request(const struct agent_config *cfg, const char *method, const char *path, const char *body, long timeout_ms, struct http_response *response) {
    memset(response, 0, sizeof(*response));
    char host[256];
    int port = 0;
    if (!parse_control_url(cfg->control_url, host, sizeof(host), &port)) {
        return -1;
    }
    long long deadline = now_millis() + (running ? timeout_ms : STOPPING_TIMEOUT_MS);
    int fd = connect_tcp(host, port, deadline);
    if (fd < 0) {
        return -1;
    }
    size_t body_len = body ? strlen(body) : 0;
    char header[2048];
    int header_len = snprintf(header, sizeof(header),
                              "%s %s HTTP/1.0\r\n"
                              "Host: %s\r\n"
                              "User-Agent: forge-agent/0.1\r\n"
                              "Content-Type: application/json\r\n"
                              "Content-Length: %zu\r\n"
                              "Authorization: Bearer %s\r\n"
                              "\r\n",
                              method, path, host, body_len, cfg->token);
    /* The body can hold secrets, so it stays in one buffer that is wiped. */
    const size_t size = HTTP_MAX_RESPONSE + 16 * 1024;
    char *raw = malloc(size + 1);
    ssize_t len = -1;
    if (raw && header_len > 0 && header_len < (int)sizeof(header) && send_all(fd, header, (size_t)header_len, deadline) &&
        send_all(fd, body ? body : "", body_len, deadline)) {
        len = receive_all(fd, raw, size, deadline, timeout_ms == POLL_TIMEOUT_MS);
    }
    close(fd);
    const char *problem = NULL;
    if (len >= 0) {
        raw[len] = '\0';
        problem = parse_response(raw, (size_t)len, response);
        secure_zero(raw, (size_t)len);
    }
    free(raw);
    if (problem) {
        fprintf(stderr, "forge-agent: %s %s: %s\n", method, path, problem);
    }
    return len >= 0 && !problem ? 0 : -1;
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

/* Copies an array of strings. Returns false if it does not fit, because running only a part would look like success. */
static bool task_json_commands(const json_value_t *object, struct task *task) {
    const json_value_t *array = json_object_get(object, "build_commands");
    size_t count = json_array_size(array);
    if (count > MAX_COMMANDS) {
        return false;
    }
    for (size_t i = 0; i < count; i++) {
        char *text = json_value_strdup(json_array_get(array, i));
        if (!text) {
            return false;
        }
        task->build_commands[task->build_command_count++] = text;
    }
    return true;
}

static bool task_json_env(const json_value_t *object, struct task *task) {
    const json_value_t *env = json_object_get(object, "env");
    size_t count = json_object_size(env);
    if (count > MAX_ENV) {
        return false;
    }
    for (size_t i = 0; i < count; i++) {
        struct env_pair *pair = &task->env[task->env_count++];
        pair->key = strdup(json_object_key_at(env, i));
        pair->value = json_value_strdup(json_object_value_at(env, i));
        if (!pair->key || !pair->value) {
            return false;
        }
    }
    return true;
}

static void task_free(struct task *task) {
    for (int i = 0; i < task->build_command_count; i++) {
        free(task->build_commands[i]);
    }
    free(task->run_command);
    for (int i = 0; i < task->env_count; i++) {
        free(task->env[i].key);
        if (task->env[i].value) {
            secure_zero(task->env[i].value, strlen(task->env[i].value));
        }
        free(task->env[i].value);
    }
}

/* Reads a task. On failure, error says why without quoting the task, which may hold secrets, and task->id is set if it was readable. The task always needs task_free. */
static bool parse_task(const char *json, struct task *task, char *error, size_t error_len) {
    memset(task, 0, sizeof(*task));
    json_value_t *root = json_parse(json, NULL);
    if (!root) {
        snprintf(error, error_len, "the task is not valid JSON");
        return false;
    }
    task->id = task_json_long_default(root, "id", 0);
    task_json_optional_string(root, "request_id", task->request_id, sizeof(task->request_id));
    if (!task->request_id[0]) {
        snprintf(task->request_id, sizeof(task->request_id), "task-%ld", task->id);
    }
    task->deployment_id = task_json_long_default(root, "deployment_id", 0);
    task->port = (int)task_json_long_default(root, "port", 0);
    const json_value_t *resources = json_object_get(root, "resources");
    task->memory_bytes = task_json_long_default(resources, "memory_bytes", 0);
    task->cpu = task_json_double_default(resources, "cpu", 0.0);
    task->volume = task_json_long_default(root, "volume", 0);
    task->new_volume = task_json_long_default(root, "new_volume", 0) != 0;
    task_json_optional_string(root, "action", task->action, sizeof(task->action));
    task_json_optional_string(root, "repo_full_name", task->repo_full_name, sizeof(task->repo_full_name));
    task->repo_credential_required = task_json_long_default(root, "repo_credential_required", 0) != 0;
    const json_value_t *health = json_object_get(root, "health");
    task->health_interval_ms = task_json_long_default(health, "interval_ms", 0);
    task->health_timeout_ms = task_json_long_default(health, "timeout_ms", 0);
    task->health_retries = (int)task_json_long_default(health, "retries", 0);
    task->run_command = json_value_strdup(json_object_get(root, "run_command"));

    const char *bad = NULL;
    if (task->id <= 0 || task->deployment_id <= 0) {
        bad = "id";
    } else if (!task_json_string(root, "type", task->type, sizeof(task->type))) {
        bad = "type";
    } else if (!task_json_string(root, "app_name", task->app_name, sizeof(task->app_name))) {
        bad = "app_name";
    } else if (!task_json_string(root, "repo_url", task->repo_url, sizeof(task->repo_url))) {
        bad = "repo_url";
    } else if (!task_json_string(root, "commit_sha", task->commit_sha, sizeof(task->commit_sha))) {
        bad = "commit_sha";
    } else if (!task_json_string(root, "workdir", task->workdir, sizeof(task->workdir)) || !task->workdir[0]) {
        bad = "workdir";
    } else if (!task->run_command) {
        bad = "run_command";
    } else if (!task_json_string(health, "path", task->health_path, sizeof(task->health_path)) ||
               task->health_interval_ms <= 0 || task->health_timeout_ms <= 0 || task->health_retries <= 0) {
        bad = "health";
    } else if (!task_json_commands(root, task)) {
        bad = "build_commands";
    } else if (!task_json_env(root, task)) {
        bad = "env";
    }
    json_value_free(root);
    if (bad) {
        snprintf(error, error_len, "the task field %s is missing, invalid or too large", bad);
    }
    return !bad;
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

/* Returns the CPUs in use since the last call that is at least a second old. The load average does not fit here: it also counts waiting processes and stays high for minutes. The caller holds metrics.mu. */
static double measure_cpu_used(void) {
    static unsigned long long last_total, last_idle;
    static double used;
    FILE *fp = fopen("/proc/stat", "r");
    if (!fp) {
        return used;
    }
    /* user nice system idle iowait irq softirq steal, in ticks since the start of the machine */
    unsigned long long ticks[8] = {0};
    int fields = fscanf(fp, "cpu %llu %llu %llu %llu %llu %llu %llu %llu", &ticks[0], &ticks[1], &ticks[2], &ticks[3],
                        &ticks[4], &ticks[5], &ticks[6], &ticks[7]);
    fclose(fp);
    if (fields != 8) {
        return used;
    }
    unsigned long long total = 0;
    for (int i = 0; i < 8; i++) {
        total += ticks[i];
    }
    unsigned long long idle = ticks[3] + ticks[4];
    double cpus = cpu_capacity();
    if (total < last_total + (unsigned long long)(cpus * (double)sysconf(_SC_CLK_TCK))) {
        return used;
    }
    /* iowait may decrease, so idle can go backwards a little. */
    double idle_share = idle > last_idle ? (double)(idle - last_idle) / (double)(total - last_total) : 0.0;
    used = idle_share < 1.0 ? cpus * (1.0 - idle_share) : 0.0;
    last_total = total;
    last_idle = idle;
    return used;
}

static void refresh_metrics(void) {
    long total = read_meminfo_kb("MemTotal") * 1024;
    long available = read_meminfo_kb("MemAvailable") * 1024;
    pthread_mutex_lock(&metrics.mu);
    metrics.cpu_used = measure_cpu_used();
    metrics.memory_capacity = total;
    metrics.memory_used = total > available ? total - available : 0;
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

/* Sends one event and returns the HTTP status, or 0 if there was no answer. */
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
        return 0;
    }
    char path[128];
    snprintf(path, sizeof(path), "/api/v1/tasks/%ld/events", task_id);
    struct http_response resp;
    int code = http_request(cfg, "POST", path, body, HTTP_TIMEOUT_MS, &resp) == 0 ? resp.status : 0;
    free(body);
    http_response_free(&resp);
    return code;
}

/* Reports the end of a task until the control plane has accepted it, because nobody else would. */
static void complete_task(const struct agent_config *cfg, long task_id, const char *request_id, const char *status, const char *message, pid_t pid, int port) {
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
        fprintf(stderr, "forge-agent: out of memory while reporting task %ld\n", task_id);
        return;
    }
    char path[128];
    snprintf(path, sizeof(path), "/api/v1/tasks/%ld/complete", task_id);
    long wait = 1000;
    for (bool accepted = false; !accepted;) {
        bool last = !running;
        struct http_response resp;
        int code = http_request(cfg, "POST", path, body, HTTP_TIMEOUT_MS, &resp) == 0 ? resp.status : 0;
        http_response_free(&resp);
        accepted = code >= 200 && code < 300;
        if (!accepted && (code == 400 || code == 404 || code == 409 || code == 413)) {
            fprintf(stderr, "forge-agent: the control plane refused the report of task %ld with status %d\n", task_id, code);
            break;
        }
        if (!accepted && last) {
            fprintf(stderr, "forge-agent: stopping without having reported task %ld\n", task_id);
            break;
        }
        if (!accepted) {
            fprintf(stderr, "forge-agent: cannot report task %ld (status %d); retrying\n", task_id, code);
            pause_millis(wait);
            wait = wait < 15000 ? wait * 2 : 30000;
        }
    }
    free(body);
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
    if (!buffer) {
        snprintf(error, error_len, "out of memory");
        close(fd);
        return NULL;
    }
    ssize_t received = -1;
    if (send(fd, request, request_len, MSG_NOSIGNAL) == (ssize_t)request_len) {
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

/* Writes the volume of a task as a field of a launcher request, or nothing if it has none. */
static const char *volume_field(const struct task *task, char *field, size_t field_len) {
    field[0] = '\0';
    if (task->volume > 0) {
        snprintf(field, field_len, ",\"volume\":{\"id\":%ld,\"new\":%s}", task->volume, task->new_volume ? "true" : "false");
    }
    return field;
}

/* Runs a launcher operation that takes a deployment and, for a handoff, a commit. */
static json_value_t *launcher_operation(const struct agent_config *cfg, const struct task *task, const char *operation, const char *commit, char *error, size_t error_len) {
    char name[256];
    if (!launcher_app_name(cfg, task, name, sizeof(name))) {
        snprintf(error, error_len, "unexpected deployment directory");
        return NULL;
    }
    char *escaped = json_escape(name);
    char volume[64];
    char *request = escaped ? format_json("{\"%s\":{\"target\":{\"app\":\"%s\",\"deployment\":%ld}%s%s%s%s}}",
                                          operation, escaped, task->deployment_id,
                                          commit ? volume_field(task, volume, sizeof(volume)) : "",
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

/* Asks the launcher to start the task's app or, when timeout_seconds is positive, one build command. Returns the PID or -1 and copies the address in the network of the app, unless address is NULL. */
static long launcher_start(const struct agent_config *cfg, const struct task *task, const char *command, long timeout_seconds, char *address, size_t address_len, char *error, size_t error_len) {
    char name[256];
    if (!launcher_app_name(cfg, task, name, sizeof(name))) {
        snprintf(error, error_len, "unexpected deployment directory");
        return -1;
    }
    char volume[64];
    char *json = format_json("{\"%s\":{\"work\":{\"memory_bytes\":%ld,\"cpu\":%.3f,\"task_id\":%ld%s,\"target\":{\"deployment\":%ld,\"app\":\"",
                             timeout_seconds > 0 ? "build" : "run", task->memory_bytes, task->cpu > 0 ? task->cpu : 1.0, task->id,
                             volume_field(task, volume, sizeof(volume)), task->deployment_id);
    json = json_format_append(json, "%s%s", name);
    json = json_format_append(json, "%s\"},\"commit\":\"%s", task->commit_sha);
    json = json_format_append(json, "%s\",\"request_id\":\"%s", task->request_id);
    json = json_format_append(json, "%s\",\"command\":\"%s\"}", command);
    char number[32];
    snprintf(number, sizeof(number), "%ld", timeout_seconds > 0 ? timeout_seconds : (long)task->port);
    if (timeout_seconds > 0) {
        json = json_format_append(json, "%s,\"timeout_seconds\":%s}}", number);
    } else {
        json = json_format_append(json, "%s,\"port\":%s,\"env\":{", number);
        for (int i = 0; i < task->env_count; i++) {
            json = json_format_append(json, i ? "%s,\"%s\":" : "%s\"%s\":", task->env[i].key);
            json = json_format_append(json, "%s\"%s\"", task->env[i].value);
        }
        json = json_format_append(json, "%s}}}%s", "");
    }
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
    if (address && !task_json_string(response, "address", address, address_len)) {
        snprintf(error, error_len, "invalid response from forge-launcher");
        pid = -1;
    }
    json_value_free(response);
    return pid;
}

enum work_state {
    WORK_UNKNOWN,
    WORK_RUNNING,
    WORK_FINISHING, /* ended, but some output was not forwarded yet */
    WORK_SUCCEEDED,
    WORK_FAILED,
};

/* Asks how the deployment's app or build command is doing. Fills error unless it is running or ended with status 0. */
static enum work_state launcher_status(const struct agent_config *cfg, const struct task *task, const char *what, char *error, size_t error_len) {
    json_value_t *response = launcher_operation(cfg, task, "status", NULL, error, error_len);
    if (!response) {
        return WORK_UNKNOWN;
    }
    char state[32] = "";
    json_value_as_string(json_object_get(response, "state"), state, sizeof(state));
    long code = task_json_long_default(response, "exit_code", -1);
    enum work_state result = WORK_FAILED;
    if (strcmp(state, "running") == 0) {
        result = WORK_RUNNING;
    } else if (strcmp(state, "exited") != 0) {
        snprintf(error, error_len, "%s is not running", what);
        result = WORK_UNKNOWN;
    } else if (task_json_long_default(response, "output_pending", 0) != 0) {
        result = WORK_FINISHING;
    } else if (code == 0) {
        result = WORK_SUCCEEDED;
    } else if (task_json_long_default(response, "timed_out", 0) != 0) {
        snprintf(error, error_len, "%s timed out", what);
    }
    if (strcmp(state, "exited") == 0 && task_json_long_default(response, "timed_out", 0) == 0) {
        bool oom = task_json_long_default(response, "oom_killed", 0) != 0;
        snprintf(error, error_len, "%s exited with status %ld%s", what, code, oom ? " after exceeding its memory limit" : "");
    }
    json_value_free(response);
    return result;
}

/* An open port alone may belong to another process, so the app itself has to be alive. */
static bool launcher_app_running(const struct agent_config *cfg, const struct task *task, char *error, size_t error_len) {
    return launcher_status(cfg, task, "app", error, error_len) == WORK_RUNNING;
}

/* Forwards one chunk of buffered output. Returns false when nothing was left. */
static bool forward_chunk(const struct agent_config *cfg) {
    char error[320];
    json_value_t *response = launcher_call(cfg, "{\"logs\":{}}", error, sizeof(error));
    if (!response) {
        return false;
    }
    pthread_mutex_lock(&metrics.mu);
    metrics.running_processes = (int)task_json_long_default(response, "running", 0);
    metrics.app_restarts = task_json_long_default(response, "restarts", 0);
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
        snprintf(notice, sizeof(notice), "%ld bytes of output were dropped", dropped);
        post_event(cfg, task_id, request_id, "warning", notice);
    }
    /* The launcher has already forgotten this chunk. Meanwhile it buffers what follows, and says how much it had to drop. */
    for (;;) {
        int code = post_event(cfg, task_id, request_id, "info", data);
        if (!running || (code != 0 && code < 500)) {
            break;
        }
        pause_millis(1000);
    }
    free(data);
    return true;
}

/* Forwards up to max_chunks of buffered output. Returns false when nothing was left. */
static bool forward_logs(const struct agent_config *cfg, int max_chunks) {
    bool more = true;
    for (int i = 0; more && i < max_chunks; i++) {
        pthread_mutex_lock(&log_mutex);
        more = forward_chunk(cfg);
        pthread_mutex_unlock(&log_mutex);
    }
    return more;
}

/* Polls the launcher for output. The launcher buffers the output of apps and drops the oldest on its own, so a slow control plane never blocks an app. */
static void *app_log_thread(void *arg) {
    const struct agent_config *cfg = arg;
    while (running) {
        if (!forward_logs(cfg, 64)) {
            sleep_millis(500);
        }
    }
    return NULL;
}

static long elapsed_millis(const struct timespec *start) {
    struct timespec now;
    clock_gettime(CLOCK_MONOTONIC, &now);
    return (now.tv_sec - start->tv_sec) * 1000L + (now.tv_nsec - start->tv_nsec) / 1000000L;
}

/* Runs git with exactly the given environment and streams its output back as task events. Returns its exit status, or 124 after a timeout. */
static int run_git_process(const struct agent_config *cfg, const struct task *task, char *const argv[], char *const envp[]) {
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
        /* Own process group, because git starts transport helpers that have to end with it. */
        setpgid(0, 0);
        dup2(pipefd[1], STDOUT_FILENO);
        dup2(pipefd[1], STDERR_FILENO);
        close_range(3, ~0U, 0);
        signal(SIGPIPE, SIG_DFL);
        execve("/usr/bin/git", argv, envp);
        _exit(127);
    }
    setpgid(pid, pid);
    close(pipefd[1]);
    char buffer[READ_CHUNK + 1];
    long limit = (long)cfg->git_timeout_seconds * 1000L;
    bool timed_out = false;
    struct timespec start;
    clock_gettime(CLOCK_MONOTONIC, &start);
    while (true) {
        long left = limit - elapsed_millis(&start);
        if (left <= 0 || !running) {
            timed_out = left <= 0;
            kill(-pid, SIGKILL);
            break;
        }
        struct pollfd pfd = {.fd = pipefd[0], .events = POLLIN};
        int ready = poll(&pfd, 1, left < 1000 ? (int)left : 1000);
        if (ready == 0 || (ready < 0 && errno == EINTR)) {
            continue;
        }
        ssize_t n = ready < 0 ? -1 : read(pipefd[0], buffer, READ_CHUNK);
        if (n < 0 && errno == EINTR) {
            continue;
        }
        if (n <= 0) {
            break;
        }
        buffer[n] = '\0';
        fputs(buffer, stdout);
        post_event(cfg, task->id, task->request_id, "info", buffer);
    }
    close(pipefd[0]);
    int status = 0;
    while (waitpid(pid, &status, 0) < 0 && errno == EINTR) {
    }
    if (timed_out) {
        post_event(cfg, task->id, task->request_id, "error", "git timed out");
        return 124;
    }
    return WIFEXITED(status) ? WEXITSTATUS(status) : 127;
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
    int rc = http_request(cfg, "POST", path, NULL, HTTP_TIMEOUT_MS, &resp);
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
    /* Exactly these variables: the agent's own environment holds the agent token. */
    char *envp[10] = {
        CHILD_PATH,
        "LANG=C.UTF-8",
        "HOME=/nonexistent",
        "GIT_CONFIG_GLOBAL=/dev/null",
        "GIT_CONFIG_NOSYSTEM=1",
        "GIT_TERMINAL_PROMPT=0",
    };
    if (!credential || !credential->has_credential) {
        return run_git_process(cfg, task, argv, envp);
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
    envp[6] = askpass_env;
    envp[7] = username_env;
    envp[8] = password_env;
    int code = run_git_process(cfg, task, argv, envp);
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

/* Runs every build command in the launcher. Returns false after writing the reason to error. */
static bool run_build_commands(const struct agent_config *cfg, const struct task *task, char *error, size_t error_len) {
    struct timespec start;
    clock_gettime(CLOCK_MONOTONIC, &start);
    for (int i = 0; i < task->build_command_count; i++) {
        post_event(cfg, task->id, task->request_id, "info", task->build_commands[i]);
        /* The limit covers the whole build. The launcher enforces it, even if the agent is gone. */
        long left = cfg->build_timeout_seconds - elapsed_millis(&start) / 1000;
        if (launcher_start(cfg, task, task->build_commands[i], left > 0 ? left : 1, NULL, 0, error, error_len) < 0) {
            return false;
        }
        enum work_state state = WORK_RUNNING;
        while (state == WORK_RUNNING || state == WORK_FINISHING) {
            if (!running) {
                snprintf(error, error_len, "the agent was stopped during the build");
                return false;
            }
            if (!forward_logs(cfg, 1)) {
                sleep_millis(200);
            }
            state = launcher_status(cfg, task, "build command", error, error_len);
        }
        /* The log thread may still be posting the last chunk; this waits for it. */
        forward_logs(cfg, 1);
        if (state != WORK_SUCCEEDED) {
            return false;
        }
    }
    return true;
}

/* Returns the free part of the filesystem that holds a path, or 1 if it cannot be read. */
static double disk_free_ratio(const char *path) {
    struct statvfs fs;
    if (statvfs(path, &fs) != 0 || fs.f_blocks == 0) {
        return 1.0;
    }
    return (double)fs.f_bavail / (double)fs.f_blocks;
}

static int run_build_task(const struct agent_config *cfg, const struct task *task) {
    char error[320] = "";
    if (!task->commit_sha[0]) {
        complete_task(cfg, task->id, task->request_id, "failed", "task has no commit sha", 0, 0);
        return 1;
    }
    /* A full disk would also stop the apps that run here. */
    if (disk_free_ratio(cfg->app_root) * 100 < cfg->min_disk_free_percent) {
        snprintf(error, sizeof(error), "the disk of the worker is almost full: less than %d%% is free", cfg->min_disk_free_percent);
        complete_task(cfg, task->id, task->request_id, "failed", error, 0, 0);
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
    /* The tree changes hands before any code of the repository runs, and git never runs on it again. */
    bool built = false;
    if (checkout_repo(cfg, task, src) != 0) {
        snprintf(error, sizeof(error), "repository checkout failed");
    } else if (launcher_simple(cfg, task, "handoff", task->commit_sha, error, sizeof(error))) {
        built = run_build_commands(cfg, task, error, sizeof(error));
    }
    if (!built) {
        char cleanup_error[320];
        if (!launcher_simple(cfg, task, "stop", NULL, cleanup_error, sizeof(cleanup_error))) {
            fprintf(stderr, "forge-agent: cannot remove failed build %ld: %s\n", task->deployment_id, cleanup_error);
        }
        complete_task(cfg, task->id, task->request_id, "failed", error, 0, 0);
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

/* Sleeps unless the agent is asked to stop. Returns whether it still runs. */
static bool pause_millis(long ms) {
    long long end = now_millis() + ms;
    for (long long left = ms; running && left > 0; left = end - now_millis()) {
        sleep_millis(left < 200 ? (long)left : 200);
    }
    return running;
}

/* Asks the app for its health path. The timeout covers the whole answer up to the status line. */
static bool health_check_once(const char *address, int port, const char *path, long timeout_ms) {
    long long deadline = now_millis() + timeout_ms;
    int fd = connect_tcp(address, port, deadline);
    if (fd < 0) {
        return false;
    }
    char req[512];
    snprintf(req, sizeof(req), "GET %s HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n", path);
    char response[16] = {0};
    size_t len = 0;
    /* "HTTP/1.1 200" is all that matters. */
    bool open = send_all(fd, req, strlen(req), deadline);
    while (open && len < 12 && wait_ready(fd, POLLIN, deadline, false)) {
        ssize_t n = recv(fd, response + len, 12 - len, 0);
        if (n > 0) {
            len += (size_t)n;
        } else if (n == 0 || (errno != EAGAIN && errno != EINTR)) {
            open = false;
        }
    }
    close(fd);
    int status = 0;
    return len == 12 && sscanf(response, "HTTP/%*3s %3d", &status) == 1 && status >= 200 && status < 400;
}

static int run_app_task(const struct agent_config *cfg, const struct task *task) {
    char error[320] = "health checks failed";
    char address[64] = "";
    long pid = launcher_start(cfg, task, task->run_command, 0, address, sizeof(address), error, sizeof(error));
    for (int i = 0; pid > 0 && i < task->health_retries; i++) {
        if (!pause_millis(task->health_interval_ms)) {
            snprintf(error, sizeof(error), "the agent was stopped during the health checks");
            break;
        }
        if (!launcher_app_running(cfg, task, error, sizeof(error))) {
            break;
        }
        /* Checked again after the probe: if the app died meanwhile, something else answered on its port. */
        if (health_check_once(address, task->port, task->health_path, task->health_timeout_ms) && launcher_app_running(cfg, task, error, sizeof(error))) {
            /* From here on the launcher starts the app again if it ends. One that never worked fails at once instead. */
            if (!launcher_simple(cfg, task, "keep", NULL, error, sizeof(error))) {
                break;
            }
            complete_task(cfg, task->id, task->request_id, "succeeded", "health checks passed", pid, task->port);
            return 0;
        }
    }
    /* Also after a failed start: without an answer the app may be running. `stop` discards buffered output, which is what explains the failure. */
    forward_logs(cfg, 64);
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
    const char *body_format = "{\"id\":\"%s\",\"hostname\":\"%s\","
                              "\"cpu_capacity\":%.2f,\"memory_capacity\":%ld,\"cpu_used\":0,\"memory_used\":0}";
    char *body = format_json(body_format,
                             id ? id : cfg->agent_id,
                             host ? host : hostname,
                             cpus,
                             mem);
    free(id);
    free(host);
    if (!body) {
        return -1;
    }
    struct http_response resp;
    int rc = http_request(cfg, "POST", "/api/v1/agents/register", body, HTTP_TIMEOUT_MS, &resp);
    free(body);
    if (rc == 0) {
        rc = resp.status >= 200 && resp.status < 300 ? 0 : -1;
        http_response_free(&resp);
    }
    return rc;
}

static void heartbeat(const struct agent_config *cfg) {
    refresh_metrics();
    pthread_mutex_lock(&metrics.mu);
    double cpu_used = metrics.cpu_used;
    long memory_used = metrics.memory_used;
    pthread_mutex_unlock(&metrics.mu);
    char *body = format_json("{\"cpu_used\":%.2f,\"memory_used\":%ld,\"task_id\":%ld}", cpu_used, memory_used, atomic_load(&current_task));
    if (!body) {
        return;
    }
    char path[256];
    snprintf(path, sizeof(path), "/api/v1/agents/%s/heartbeat", cfg->agent_id);
    struct http_response resp;
    int code = http_request(cfg, "POST", path, body, HEARTBEAT_TIMEOUT_MS, &resp) == 0 ? resp.status : 0;
    free(body);
    http_response_free(&resp);
    if (code >= 200 && code < 300) {
        pthread_mutex_lock(&metrics.mu);
        metrics.last_heartbeat = time(NULL);
        pthread_mutex_unlock(&metrics.mu);
    } else if (code == 404) {
        /* The control plane does not know this agent, for example because its database was replaced. */
        register_agent(cfg);
    } else {
        fprintf(stderr, "forge-agent: heartbeat failed (status %d)\n", code);
    }
}

/* Heartbeats have their own thread, so that neither a long build nor a waiting poll makes a healthy worker look offline. */
static void *heartbeat_thread(void *arg) {
    const struct agent_config *cfg = arg;
    while (running) {
        long long start = now_millis();
        heartbeat(cfg);
        long long left = HEARTBEAT_INTERVAL_MS - (now_millis() - start);
        pause_millis(left > 1000 ? (long)left : 1000);
    }
    return NULL;
}

// Validates and dispatches one control-plane task into the build, run, or stop execution paths.
static void handle_task(const struct agent_config *cfg, const char *json) {
    struct task task;
    char error[320];
    bool valid = parse_task(json, &task, error, sizeof(error));
    atomic_store(&current_task, task.id);
    if (!valid) {
        fprintf(stderr, "forge-agent: task %ld rejected: %s\n", task.id, error);
        if (task.id > 0) {
            complete_task(cfg, task.id, task.request_id, "failed", error, 0, 0);
        }
    } else if (!task_security_valid(cfg, &task)) {
        complete_task(cfg, task.id, task.request_id, "failed", "task failed security validation", 0, 0);
    } else if (strcmp(task.action, "stop") == 0) {
        run_stop_task(cfg, &task);
    } else if (strcmp(task.type, "build") == 0) {
        run_build_task(cfg, &task);
    } else if (strcmp(task.type, "run") == 0) {
        run_app_task(cfg, &task);
    } else {
        complete_task(cfg, task.id, task.request_id, "failed", "unknown task type", 0, 0);
    }
    atomic_store(&current_task, 0);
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
        long restarts = metrics.app_restarts;
        time_t last = metrics.last_heartbeat;
        pthread_mutex_unlock(&metrics.mu);

        char *body = format_json(
                    "# HELP forge_agent_cpu_used CPUs in use on the worker.\n"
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
                    "# HELP forge_agent_app_restarts_total Apps started again after they ended by themselves, since the launcher started.\n"
                    "# TYPE forge_agent_app_restarts_total counter\n"
                    "forge_agent_app_restarts_total %ld\n"
                    "# HELP forge_agent_last_heartbeat_seconds Last heartbeat unix timestamp.\n"
                    "# TYPE forge_agent_last_heartbeat_seconds gauge\n"
                    "forge_agent_last_heartbeat_seconds %ld\n"
                    "# HELP forge_agent_disk_free_ratio Free part of the filesystem with the deployments.\n"
                    "# TYPE forge_agent_disk_free_ratio gauge\n"
                    "forge_agent_disk_free_ratio %.4f\n",
                    cpu_used,
                    memory_used,
                    memory_cap,
                    processes,
                    restarts,
                    (long)last,
                    disk_free_ratio(cfg->app_root));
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
        pause_millis(2000);
    }

    pthread_t beat_thread;
    if (pthread_create(&beat_thread, NULL, heartbeat_thread, &cfg) != 0) {
        fprintf(stderr, "forge-agent: cannot start the heartbeat thread\n");
        return 1;
    }

    char path[256];
    snprintf(path, sizeof(path), "/api/v1/agents/%s/tasks", cfg.agent_id);
    while (running) {
        struct http_response resp;
        if (http_request(&cfg, "GET", path, NULL, POLL_TIMEOUT_MS, &resp) == 0 && resp.status == 200) {
            handle_task(&cfg, resp.body);
        }
        http_response_free(&resp);
        pause_millis(cfg.poll_sleep_seconds * 1000L);
    }
    pthread_join(beat_thread, NULL);
    pthread_join(log_thread, NULL);
    return 0;
}
