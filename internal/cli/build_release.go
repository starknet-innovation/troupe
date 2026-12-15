//go:build !dev

package cli

// A release build has only the end-user commands.

var devEntries []entry

const devBuild = false
