//go:build !windows

package apps

func enumerateFullPCRoots() []AppFsPathRule {
	return []AppFsPathRule{{Path: "/", Access: "read-write"}}
}
