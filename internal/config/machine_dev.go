//go:build dev

package config

import (
	"errors"
	"regexp"
	"strings"
)

// The kits troupe watch follows are a setting because troupe itself names no kit.
func init() {
	Settings = append(Settings, Setting{
		Key:     watchKits,
		stored:  "string",
		Help:    "The published kits troupe watch follows (dev build), such as helper,writer.",
		Default: "none",
		parse: func(text string) (any, error) {
			seen := map[string]bool{}
			for _, kit := range strings.Split(text, ",") {
				if !kitName.MatchString(kit) || seen[kit] {
					return nil, errors.New("kit types separated by commas, each once, such as helper,writer")
				}
				seen[kit] = true
			}
			return text, nil
		},
	})
}

var kitName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// WatchKits is the watch-kits setting; nil when unset.
func WatchKits() ([]string, error) {
	text, set, err := Get(watchKits)
	if err != nil || !set {
		return nil, err
	}
	return strings.Split(text, ","), nil
}
