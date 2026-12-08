package cli

import "io/fs"

// ownedByMe reports true: Windows protects the user's profile folders by their ACLs.
func ownedByMe(fs.FileInfo) bool { return true }
