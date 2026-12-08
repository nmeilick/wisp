package remote

// checkPrivate accepts every token file on Windows, where files in the user's profile are private by default and
// mode bits do not describe access.
func checkPrivate(string) error { return nil }
