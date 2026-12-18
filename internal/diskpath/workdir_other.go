//go:build !windows

package diskpath

func processDir(dir string) (string, error) {
	return dir, nil
}
