package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// ParseReleaseRules reads the content of ReleaseFile as strictly as a release host does (policyAt): an
// unknown field, or anything after the one object, is refused.
func ParseReleaseRules(raw []byte) (ReleaseRules, error) {
	var r ReleaseRules
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil {
		return ReleaseRules{}, errors.New("not the content of " + ReleaseFile)
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ReleaseRules{}, errors.New("more than one JSON object")
	}
	return r, nil
}
