#include <errno.h>
#include <inttypes.h>
#include <libproc.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

// 字段与 flavor 取自 XNU proc_info_private.h，仅用于隔离诊断。
struct unique_info {
    uint8_t uuid[16];
    uint64_t unique, parent_unique;
    int32_t version, original_parent_version;
    uint64_t reserved[2];
};
struct coalition_info { uint64_t ids[2]; uint64_t reserved[3]; };
struct record {
    int stage;
    pid_t pid, ppid, sid;
    struct unique_info unique;
    struct coalition_info coalition;
};
_Static_assert(sizeof(struct unique_info) == 56, "private unique ABI size");

static void fail(const char *operation) { perror(operation); exit(2); }

static struct record inspect(int stage) {
    struct record r = {.stage = stage, .pid = getpid(), .ppid = getppid(), .sid = getsid(0)};
    if (proc_pidinfo(r.pid, 17, 0, &r.unique, sizeof(r.unique)) != sizeof(r.unique)) fail("unique info");
    if (proc_pidinfo(r.pid, 20, 0, &r.coalition, sizeof(r.coalition)) != sizeof(r.coalition)) fail("coalition info");
    return r;
}

static void emit(int fd, int stage) {
    struct record r = inspect(stage);
    if (write(fd, &r, sizeof(r)) != sizeof(r)) fail("write record");
}

static void print_record(struct record r) {
    printf("stage=%d pid=%d ppid=%d sid=%d unique=%" PRIu64 " parent_unique=%" PRIu64
           " coalitions=%" PRIu64 ",%" PRIu64 "\n", r.stage, r.pid, r.ppid, r.sid,
           r.unique.unique, r.unique.parent_unique, r.coalition.ids[0], r.coalition.ids[1]);
}

int main(int argc, char **argv) {
    setbuf(stdout, NULL);
    if (argc == 3 && strcmp(argv[1], "leaf") == 0) {
        emit(atoi(argv[2]), 3);
        return 0;
    }
    print_record(inspect(0));
    int records[2], gate[2];
    if (pipe(records) != 0 || pipe(gate) != 0) fail("pipe");
    pid_t worker = fork();
    if (worker < 0) fail("fork worker");
    if (worker == 0) {
        close(records[0]); close(gate[1]);
        emit(records[1], 1);
        pid_t middle = fork();
        if (middle < 0) _exit(2);
        if (middle == 0) {
            emit(records[1], 2);
            pid_t leaf = fork();
            if (leaf < 0) _exit(2);
            if (leaf == 0) {
                if (setsid() < 0) _exit(2);
                char token;
                if (read(gate[0], &token, 1) != 1) _exit(2);
                close(gate[0]);
                char fd[20];
                snprintf(fd, sizeof(fd), "%d", records[1]);
                execl(argv[0], argv[0], "leaf", fd, NULL);
                _exit(2);
            }
            _exit(0);
        }
        int status;
        if (waitpid(middle, &status, 0) != middle) _exit(2);
        _exit(status != 0);
    }
    close(records[1]); close(gate[0]);
    int status;
    if (waitpid(worker, &status, 0) != worker || status != 0) fail("reap worker");
    if (write(gate[1], "x", 1) != 1) fail("release orphan leaf");
    close(gate[1]);
    struct record r;
    ssize_t size;
    unsigned int seen = 0;
    while ((size = read(records[0], &r, sizeof(r))) > 0) {
        if (size != sizeof(r)) fail("partial record");
        seen |= 1U << r.stage;
        print_record(r);
        if (r.stage == 2) {
            struct unique_info gone;
            errno = 0;
            int result = proc_pidinfo(r.pid, 17, 0, &gone, sizeof(gone));
            printf("reaped intermediate query pid=%d result=%d errno=%d (%s)\n",
                   r.pid, result, errno, strerror(errno));
        }
    }
    if (size < 0) fail("read record");
    close(records[0]);
    puts("all own record writers exited; no external process listing performed");
    return seen == 14 ? 0 : 2;
}
