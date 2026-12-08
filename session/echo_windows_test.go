package session_test

// setEcho does nothing: ConPTY sessions cannot tell hidden input.
func setEcho(bool) {}

// setCanonical does nothing: the tests that need it do not run on Windows.
func setCanonical(bool) {}
