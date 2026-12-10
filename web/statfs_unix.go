//go:build unix

package web

import "syscall"

func diskUsage(path string) diskJSON {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return diskJSON{}
	}
	bs := int64(s.Bsize)
	return diskJSON{Total: int64(s.Blocks) * bs, Used: int64(s.Blocks-s.Bfree) * bs, Avail: int64(s.Bavail) * bs}
}
