#define _GNU_SOURCE

/*
 * forge-build-runner executes one build command inside the Linux isolation
 * primitives Forge uses instead of a container runtime: cgroups v2 for limits
 * and user/PID/mount namespaces for process separation.
 */

#include <errno.h>
#include <fcntl.h>
#include <sched.h>
#include <signal.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

#define STACK_SIZE (1024 * 1024)

struct runner_config {
    const char *workdir;
    const char *cgroup;
    const char *memory_bytes;
    const char *cpu_quota;
    const char *shell_command;
    bool require_isolation;
};

struct child_config {
    const struct runner_config *cfg;
    int sync_fd;
};

static void usage(const char *program) {
    fprintf(stderr,
            "usage: %s [--require-isolation] --workdir DIR --cgroup NAME [--memory-bytes BYTES] [--cpu-quota QUOTA] -- COMMAND [ARGS...]\n",
            program);
}

static int write_file(const char *path, const char *value) {
    /* O_NOFOLLOW avoids accidentally writing through symlinks in privileged cgroup paths. */
    int fd = open(path, O_WRONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) {
        return -1;
    }
    size_t len = strlen(value);
    ssize_t written = 0;
    while ((size_t)written < len) {
        ssize_t n = write(fd, value + written, len - (size_t)written);
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            close(fd);
            return -1;
        }
        written += n;
    }
    close(fd);
    return written == (ssize_t)len ? 0 : -1;
}

static bool safe_cgroup_name(const char *name) {
    /* Cgroup names are appended under /sys/fs/cgroup/forge; keep them path-safe. */
    if (!name || !name[0] || name[0] == '.' || name[0] == '-') {
        return false;
    }
    for (const unsigned char *p = (const unsigned char *)name; *p; p++) {
        if ((*p >= 'a' && *p <= 'z') || (*p >= 'A' && *p <= 'Z') || (*p >= '0' && *p <= '9') || *p == '_' || *p == '-' || *p == '.') {
            continue;
        }
        return false;
    }
    return true;
}

static bool numeric_arg(const char *value) {
    if (!value || !value[0]) {
        return false;
    }
    for (const unsigned char *p = (const unsigned char *)value; *p; p++) {
        if (*p < '0' || *p > '9') {
            return false;
        }
    }
    return true;
}

static int mkdir_p(const char *path) {
    char tmp[512];
    size_t len = strlen(path);
    if (len >= sizeof(tmp)) {
        errno = ENAMETOOLONG;
        return -1;
    }
    memcpy(tmp, path, len + 1);
    for (char *p = tmp + 1; *p; p++) {
        if (*p == '/') {
            *p = '\0';
            if (mkdir(tmp, 0755) < 0 && errno != EEXIST) {
                return -1;
            }
            *p = '/';
        }
    }
    if (mkdir(tmp, 0755) < 0 && errno != EEXIST) {
        return -1;
    }
    return 0;
}

static int configure_cgroup(const struct runner_config *cfg, char *path, size_t path_len) {
    if (!safe_cgroup_name(cfg->cgroup)) {
        return -1;
    }
    if (snprintf(path, path_len, "/sys/fs/cgroup/forge/%s", cfg->cgroup) >= (int)path_len) {
        errno = ENAMETOOLONG;
        return -1;
    }
    if (mkdir_p(path) < 0) {
        fprintf(stderr, "forge-build-runner: cgroup setup skipped: %s\n", strerror(errno));
        return -1;
    }

    char file[640];
    if (cfg->memory_bytes && cfg->memory_bytes[0] != '\0') {
        if (!numeric_arg(cfg->memory_bytes)) {
            fprintf(stderr, "forge-build-runner: invalid memory limit\n");
            return -1;
        }
        if (snprintf(file, sizeof(file), "%s/memory.max", path) >= (int)sizeof(file)) {
            return -1;
        }
        if (write_file(file, cfg->memory_bytes) < 0) {
            fprintf(stderr, "forge-build-runner: memory.max not applied: %s\n", strerror(errno));
        }
    }
    if (cfg->cpu_quota && cfg->cpu_quota[0] != '\0') {
        char cpu_max[128];
        if (!numeric_arg(cfg->cpu_quota)) {
            fprintf(stderr, "forge-build-runner: invalid cpu quota\n");
            return -1;
        }
        if (snprintf(cpu_max, sizeof(cpu_max), "%s 100000", cfg->cpu_quota) >= (int)sizeof(cpu_max)) {
            return -1;
        }
        if (snprintf(file, sizeof(file), "%s/cpu.max", path) >= (int)sizeof(file)) {
            return -1;
        }
        if (write_file(file, cpu_max) < 0) {
            fprintf(stderr, "forge-build-runner: cpu.max not applied: %s\n", strerror(errno));
        }
    }
    return 0;
}

static void attach_pid_to_cgroup(const char *cgroup_path, pid_t pid) {
    if (!cgroup_path || cgroup_path[0] == '\0') {
        return;
    }
    char file[640];
    char value[64];
    if (snprintf(file, sizeof(file), "%s/cgroup.procs", cgroup_path) >= (int)sizeof(file)) {
        return;
    }
    snprintf(value, sizeof(value), "%ld", (long)pid);
    if (write_file(file, value) < 0) {
        fprintf(stderr, "forge-build-runner: cgroup attach skipped: %s\n", strerror(errno));
    }
}

static int child_main(void *arg) {
    struct child_config *child = (struct child_config *)arg;
    const struct runner_config *cfg = child->cfg;

    if (child->sync_fd >= 0) {
        /* The parent writes uid/gid maps before releasing the namespaced child. */
        char ready = 0;
        if (read(child->sync_fd, &ready, 1) != 1) {
            _exit(127);
        }
        close(child->sync_fd);
    }
    if (chdir(cfg->workdir) < 0) {
        fprintf(stderr, "forge-build-runner: chdir(%s): %s\n", cfg->workdir, strerror(errno));
        _exit(127);
    }
    if (mount(NULL, "/", NULL, MS_REC | MS_PRIVATE, NULL) < 0 && errno != EPERM) {
        fprintf(stderr, "forge-build-runner: mount propagation setup failed: %s\n", strerror(errno));
    }
    // Forge intentionally executes allowed-repository build commands inside this runner after argument validation and isolation setup.
    // codeql[cpp/uncontrolled-process-operation]
    execl("/bin/sh", "sh", "-lc", cfg->shell_command, (char *)NULL);
    fprintf(stderr, "forge-build-runner: execl(/bin/sh): %s\n", strerror(errno));
    _exit(127);
}

static int wait_for_child(pid_t pid) {
    int status = 0;
    while (waitpid(pid, &status, 0) < 0) {
        if (errno == EINTR) {
            continue;
        }
        perror("forge-build-runner: waitpid");
        return 127;
    }
    if (WIFEXITED(status)) {
        return WEXITSTATUS(status);
    }
    if (WIFSIGNALED(status)) {
        return 128 + WTERMSIG(status);
    }
    return 127;
}

static int run_with_fork(const struct runner_config *cfg, const char *cgroup_path) {
    pid_t pid = fork();
    if (pid < 0) {
        perror("forge-build-runner: fork");
        return 127;
    }
    if (pid == 0) {
        struct child_config child = {.cfg = cfg};
        child_main(&child);
    }
    attach_pid_to_cgroup(cgroup_path, pid);
    return wait_for_child(pid);
}

static int write_id_map(pid_t pid, const char *name, uid_t inside, uid_t outside) {
    char path[128];
    char value[128];
    snprintf(path, sizeof(path), "/proc/%ld/%s", (long)pid, name);
    snprintf(value, sizeof(value), "%ld %ld 1\n", (long)inside, (long)outside);
    return write_file(path, value);
}

static int setup_user_namespace(pid_t pid) {
    char path[128];
    snprintf(path, sizeof(path), "/proc/%ld/setgroups", (long)pid);
    if (write_file(path, "deny\n") < 0 && errno != ENOENT) {
        return -1;
    }
    if (write_id_map(pid, "uid_map", 0, getuid()) < 0) {
        return -1;
    }
    if (write_id_map(pid, "gid_map", 0, getgid()) < 0) {
        return -1;
    }
    return 0;
}

static int run_isolated(const struct runner_config *cfg, const char *cgroup_path) {
    /*
     * In production the agent passes --require-isolation, so namespace setup
     * failures fail closed. Local/dev runs can fall back to fork for easier
     * iteration on hosts without user namespaces enabled.
     */
    void *stack = malloc(STACK_SIZE);
    if (!stack) {
        if (cfg->require_isolation) {
            fprintf(stderr, "forge-build-runner: cannot allocate namespace stack\n");
            return 127;
        }
        return run_with_fork(cfg, cgroup_path);
    }
    int sync_pipe[2];
    if (pipe(sync_pipe) < 0) {
        free(stack);
        if (cfg->require_isolation) {
            fprintf(stderr, "forge-build-runner: cannot create namespace sync pipe: %s\n", strerror(errno));
            return 127;
        }
        return run_with_fork(cfg, cgroup_path);
    }
    struct child_config child = {.cfg = cfg, .sync_fd = sync_pipe[0]};
    int flags = CLONE_NEWUSER | CLONE_NEWPID | CLONE_NEWNS | SIGCHLD;
    pid_t pid = clone(child_main, (char *)stack + STACK_SIZE, flags, &child);
    close(sync_pipe[0]);
    if (pid < 0) {
        close(sync_pipe[1]);
        if (errno == EPERM || errno == EINVAL) {
            fprintf(stderr, "forge-build-runner: namespaces unavailable: %s\n", strerror(errno));
            free(stack);
            if (cfg->require_isolation) {
                return 127;
            }
            return run_with_fork(cfg, cgroup_path);
        }
        perror("forge-build-runner: clone");
        free(stack);
        return 127;
    }
    if (setup_user_namespace(pid) < 0) {
        fprintf(stderr, "forge-build-runner: user namespace setup failed: %s\n", strerror(errno));
        close(sync_pipe[1]);
        int code = wait_for_child(pid);
        free(stack);
        if (cfg->require_isolation) {
            return 127;
        }
        return code == 127 ? run_with_fork(cfg, cgroup_path) : code;
    }
    if (write(sync_pipe[1], "1", 1) != 1) {
        fprintf(stderr, "forge-build-runner: namespace sync failed: %s\n", strerror(errno));
        close(sync_pipe[1]);
        kill(pid, SIGKILL);
        int code = wait_for_child(pid);
        free(stack);
        return code;
    }
    close(sync_pipe[1]);
    attach_pid_to_cgroup(cgroup_path, pid);
    int code = wait_for_child(pid);
    free(stack);
    return code;
}

static bool parse_args(int argc, char **argv, struct runner_config *cfg) {
    memset(cfg, 0, sizeof(*cfg));
    int i = 1;
    while (i < argc) {
        if (strcmp(argv[i], "--") == 0) {
            /* Only the agent's canonical shell invocation is accepted. */
            if (i + 4 != argc || strcmp(argv[i + 1], "/bin/sh") != 0 || strcmp(argv[i + 2], "-lc") != 0) {
                return false;
            }
            cfg->shell_command = argv[i + 3];
            break;
        }
        if (strcmp(argv[i], "--require-isolation") == 0) {
            cfg->require_isolation = true;
            i++;
            continue;
        }
        if (i + 1 >= argc) {
            return false;
        }
        if (strcmp(argv[i], "--workdir") == 0) {
            cfg->workdir = argv[i + 1];
        } else if (strcmp(argv[i], "--cgroup") == 0) {
            cfg->cgroup = argv[i + 1];
        } else if (strcmp(argv[i], "--memory-bytes") == 0) {
            cfg->memory_bytes = argv[i + 1];
        } else if (strcmp(argv[i], "--cpu-quota") == 0) {
            cfg->cpu_quota = argv[i + 1];
        } else {
            return false;
        }
        i += 2;
    }
    return cfg->workdir && cfg->cgroup && safe_cgroup_name(cfg->cgroup) && cfg->shell_command;
}

int main(int argc, char **argv) {
    struct runner_config cfg;
    if (!parse_args(argc, argv, &cfg)) {
        usage(argv[0]);
        return 2;
    }

    char cgroup_path[512] = {0};
    configure_cgroup(&cfg, cgroup_path, sizeof(cgroup_path));
    return run_isolated(&cfg, cgroup_path);
}
