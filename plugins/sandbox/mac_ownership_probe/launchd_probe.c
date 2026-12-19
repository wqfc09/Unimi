#include <errno.h>
#include <inttypes.h>
#include <libproc.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/time.h>
#include <unistd.h>

// 仅使用 XNU 私有 ABI 读取自身 coalition，不创建或改变 coalition。
struct coalition_info { uint64_t ids[2]; uint64_t reserved[3]; };

static void fail(const char *operation) { perror(operation); exit(2); }

static void report(const char *phase) {
    struct coalition_info info;
    if (proc_pidinfo(getpid(), 20, 0, &info, sizeof(info)) != sizeof(info)) fail("self coalition info");
    char line[512];
    int size = snprintf(line, sizeof(line),
        "{\"phase\":\"%s\",\"pid\":%d,\"ppid\":%d,\"pgid\":%d,\"sid\":%d,\"uid\":%d,"
        "\"resource_coalition\":%" PRIu64 ",\"jetsam_coalition\":%" PRIu64 "}\n",
        phase, getpid(), getppid(), getpgrp(), getsid(0), getuid(), info.ids[0], info.ids[1]);
    if (size < 0 || (size_t)size >= sizeof(line)) exit(2);
    if (write(STDOUT_FILENO, line, (size_t)size) != size) fail("write facts");
}

int main(int argc, char **argv) {
    if (signal(SIGALRM, SIG_DFL) == SIG_ERR) fail("SIGALRM default");
    sigset_t alarm_signal;
    if (sigemptyset(&alarm_signal) != 0 || sigaddset(&alarm_signal, SIGALRM) != 0 ||
        sigprocmask(SIG_UNBLOCK, &alarm_signal, NULL) != 0) fail("SIGALRM unblock");
    // exec 保留已有 timer；每个进程的八秒上限不会因本次 exec 重新计时。
    struct itimerval timer;
    if (getitimer(ITIMER_REAL, &timer) != 0) fail("getitimer");
    if (timer.it_value.tv_sec == 0 && timer.it_value.tv_usec == 0) alarm(8);
    if (argc != 2) return 2;
    if (strcmp(argv[1], "baseline") == 0) { report("baseline"); return 0; }
    if (strcmp(argv[1], "leaf") == 0) {
        report("leaf-start");
        sleep(2);
        report("leaf-after-parent-exit");
        return 0;
    }
    if (strcmp(argv[1], "job") != 0) return 2;
    report("job-start");
    int ready[2];
    if (pipe(ready) != 0) fail("pipe");
    pid_t child = fork();
    if (child < 0) fail("fork");
    if (child == 0) {
        alarm(8);
        close(ready[0]);
        if (setsid() < 0) fail("setsid");
        if (write(ready[1], "x", 1) != 1) fail("child ready");
        close(ready[1]);
        execl(argv[0], argv[0], "leaf", NULL);
        fail("exec leaf");
    }
    close(ready[1]);
    char token;
    if (read(ready[0], &token, 1) != 1) fail("wait child ready");
    close(ready[0]);
    report("job-exits-after-child-setsid");
    return 0;
}
