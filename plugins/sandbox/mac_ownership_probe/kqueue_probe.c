#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/event.h>
#include <sys/wait.h>
#include <unistd.h>

static void fail(const char *operation) {
    perror(operation);
    exit(2);
}

// 只操作本次 fork 的 helper；孙进程自行退出，未注册任何常驻服务。
int main(int argc, char **argv) {
    setbuf(stdout, NULL);
    if (argc == 2 && strcmp(argv[1], "leaf") == 0) {
        printf("leaf pid=%d ppid=%d sid=%d exec=ok\n", getpid(), getppid(), getsid(0));
        sleep(1);
        puts("leaf done");
        return 0;
    }
    int gate[2];
    if (pipe(gate) != 0) fail("pipe");
    pid_t worker = fork();
    if (worker < 0) fail("fork worker");
    if (worker == 0) {
        close(gate[1]);
        char token;
        if (read(gate[0], &token, 1) != 1) _exit(2);
        close(gate[0]);
        pid_t leaf = fork();
        if (leaf < 0) _exit(2);
        if (leaf == 0) {
            if (setsid() < 0) _exit(2);
            // 给父进程退出和回收留下确定窗口，然后 exec 同一个测试程序。
            usleep(200000);
            execl(argv[0], argv[0], "leaf", NULL);
            _exit(2);
        }
        printf("worker pid=%d forked=%d then exits\n", getpid(), leaf);
        _exit(0);
    }
    close(gate[0]);
    int queue = kqueue();
    if (queue < 0) fail("kqueue");
    struct kevent change;
    EV_SET(&change, worker, EVFILT_PROC, EV_ADD | EV_CLEAR,
           NOTE_TRACK | NOTE_FORK | NOTE_EXEC | NOTE_EXIT, 0, NULL);
    errno = 0;
    int result = kevent(queue, &change, 1, NULL, 0, NULL);
    printf("register NOTE_TRACK result=%d errno=%d (%s)\n", result, errno, strerror(errno));
    if (result != 0) {
        EV_SET(&change, worker, EVFILT_PROC, EV_ADD | EV_CLEAR,
               NOTE_FORK | NOTE_EXEC | NOTE_EXIT, 0, NULL);
        if (kevent(queue, &change, 1, NULL, 0, NULL) != 0) fail("register baseline");
    }
    if (write(gate[1], "x", 1) != 1) fail("release worker");
    close(gate[1]);
    for (;;) {
        struct timespec timeout = {2, 0};
        struct kevent events[8];
        int count = kevent(queue, NULL, 0, events, 8, &timeout);
        if (count < 0) fail("wait event");
        if (count == 0) break;
        for (int i = 0; i < count; ++i) {
            printf("event ident=%lu flags=0x%x fflags=0x%x data=%ld\n",
                   events[i].ident, events[i].flags, events[i].fflags, events[i].data);
        }
    }
    int status;
    if (waitpid(worker, &status, 0) != worker) fail("reap worker");
    close(queue);
    printf("worker reaped status=%d; leaf had time to finish\n", status);
    return status != 0;
}
