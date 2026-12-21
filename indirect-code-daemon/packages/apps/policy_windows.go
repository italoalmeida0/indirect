//go:build windows

package apps

import "golang.org/x/sys/windows"

// enumerateFullPCRoots returns logical Windows drive roots via the zero-I/O
// GetLogicalDrives bitmask so disconnected SMB shares or idle optical drives
// never stall app.files.roots().
func enumerateFullPCRoots() []AppFsPathRule {
	mask, err := windows.GetLogicalDrives()
	if err != nil || mask == 0 {
		return []AppFsPathRule{{Path: `C:\`, Access: "read-write"}}
	}
	out := make([]AppFsPathRule, 0, 8)
	for i := uint(0); i < 26; i++ {
		if mask&(1<<i) != 0 {
			drive := string([]byte{byte('A' + i), ':', '\\'})
			out = append(out, AppFsPathRule{Path: drive, Access: "read-write"})
		}
	}
	if len(out) == 0 {
		return []AppFsPathRule{{Path: `C:\`, Access: "read-write"}}
	}
	return out
}
