package app

import (
	"mime"
	"strings"
)

// TextualMediaType identifies source documents requiring maintenance.
func TextualMediaType(value string) (bool, error) {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false, ErrSourceInvalid
	}
	return strings.HasPrefix(strings.ToLower(mediaType), "text/"), nil
}
