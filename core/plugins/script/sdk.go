package script

import (
	"bytes"
	_ "embed"
	"os"
	"path/filepath"
)

//go:embed sdk/cortex.py
var sdkSource []byte

// installSDK writes the Python SDK to ~/.cortex/plugins/_sdk/cortex.py when it is
// missing or differs from the one this binary carries, and returns its directory
// for the workers' PYTHONPATH, so `from cortex import on` works with nothing to
// install. The folder starts with "_", so no slot runs it as a script, and an
// upgrade of Cortex upgrades the SDK with it.
func installSDK() (string, error) {
	root, err := SlotDir("")
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "_sdk")
	if err := refusePortableLink(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "cortex.py")
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, sdkSource) {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	// A link planted at the temp name would take the write elsewhere: removed first, and
	// created exclusively, so the write lands in a new file here (CodeRabbit on #2478). A
	// leftover from a crashed write goes the same way.
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, werr := f.Write(sdkSource)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if err := werr; err != nil {
		return "", err
	}
	return dir, os.Rename(tmp, path)
}
