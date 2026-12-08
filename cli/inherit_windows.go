package cli

// keepFromChildren does nothing on Windows, where a child inherits only the handles it is given explicitly.
func keepFromChildren(fd int) {}
