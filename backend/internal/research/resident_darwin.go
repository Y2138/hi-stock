//go:build darwin && cgo

package research

/*
#include <libproc.h>
static uint64_t worker_rss(int pid) {
    struct proc_taskinfo info = {0};
    int n = proc_pidinfo(pid, PROC_PIDTASKINFO, 0, &info, sizeof(info));
    if (n != sizeof(info)) return 0;
    return info.pti_resident_size;
}
*/
import "C"

func workerRSS(pid int) uint64 { return uint64(C.worker_rss(C.int(pid))) }
