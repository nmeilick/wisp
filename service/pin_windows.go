package service

// pinBinary has nothing to do on Windows: a running binary cannot be deleted there. An update that renames the
// binary aside and puts a new file at its path makes new holders start from the new file.
func pinBinary(string, string) (*pinnedExe, error) { return nil, nil }
