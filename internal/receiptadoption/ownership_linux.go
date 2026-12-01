//go:build linux

package receiptadoption

import (
	"os"
	"syscall"
)

func secureJournalOwner(info os.FileInfo, singleLink bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (!singleLink || stat.Nlink == 1)
}
