#include <dlfcn.h>
#include <errno.h>
#include <inttypes.h>
#include <libproc.h>
#include <spawn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

// 诊断使用 XNU proc_info_private.h 中的 ABI；不作为生产接口。
struct coalition_info { uint64_t ids[2]; uint64_t reserved[3]; };
typedef int (*create_fn)(uint64_t *, uint32_t);
typedef int (*coalition_fn)(uint64_t, uint32_t);
typedef int (*spawn_coalition_fn)(const posix_spawnattr_t *, uint64_t, int, int);
extern char **environ;

int main(int argc, char **argv) {
    if (argc == 2 && strcmp(argv[1], "noop") == 0) return 0;
    setbuf(stdout, NULL);
    struct coalition_info info = {0};
    int size = proc_pidinfo(getpid(), 20, 0, &info, sizeof(info));
    if (size != sizeof(info)) { perror("self coalition info"); return 2; }
    printf("self pid=%d uid=%d coalition resource=%" PRIu64 " jetsam=%" PRIu64 "\n",
           getpid(), getuid(), info.ids[0], info.ids[1]);
    create_fn create = (create_fn)dlsym(RTLD_DEFAULT, "coalition_create");
    coalition_fn terminate = (coalition_fn)dlsym(RTLD_DEFAULT, "coalition_terminate");
    coalition_fn reap = (coalition_fn)dlsym(RTLD_DEFAULT, "coalition_reap");
    spawn_coalition_fn assign = (spawn_coalition_fn)dlsym(RTLD_DEFAULT, "posix_spawnattr_setcoalition_np");
    if (!create || !terminate || !reap || !assign) {
        fprintf(stderr, "required private diagnostic symbol unavailable\n");
        return 2;
    }
    for (int type = 0; type < 2; ++type) {
        uint64_t id = 0;
        errno = 0;
        int result = create(&id, (uint32_t)type << 4);
        printf("coalition_create type=%d result=%d errno=%d (%s) id=%" PRIu64 "\n",
               type, result, errno, strerror(errno), id);
        // 仅在创建成功时清理本次创建的空 coalition。
        if (result == 0 && (terminate(id, 0) != 0 || reap(id, 0) != 0)) {
            perror("cleanup own coalition");
            return 2;
        }
    }
    posix_spawnattr_t attr;
    int result = posix_spawnattr_init(&attr);
    if (result != 0) return 2;
    result = assign(&attr, info.ids[0], 0, 0);
    printf("setcoalition own-resource attr result=%d\n", result);
    if (result != 0) return 2;
    pid_t child;
    char *child_argv[] = {argv[0], "noop", NULL};
    result = posix_spawn(&child, argv[0], NULL, &attr, child_argv, environ);
    printf("spawn explicitly assigned own coalition result=%d (%s)\n", result, strerror(result));
    posix_spawnattr_destroy(&attr);
    if (result == 0) {
        int status;
        if (waitpid(child, &status, 0) != child || status != 0) return 2;
    }
    return 0;
}
