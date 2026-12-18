package diskpath

// ProcessDir returns dir in a form that exec.Cmd can use as its working directory. Windows cannot start a process
// in a directory whose path is 248 characters or longer, so on Windows ProcessDir returns the 8.3 short form of such
// a directory when Windows has one, and an error when the path stays too long. Other platforms return dir unchanged.
func ProcessDir(dir string) (string, error) {
	return processDir(dir)
}
