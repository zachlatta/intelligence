package hostclient

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// BotFilesProtocol negotiates a dictionary scoped to one ordered WebSocket.
// Without agreement every command uses its ordinary self-contained frame.
const BotFilesProtocol = "bot-files-v1"

const (
	botFilesFrame  = "bot_files"
	minFileLiteral = 96
)

// BotFileStream remembers complete file objects in wire order. The server
// keeps just their digests and lengths. The host keeps immutable JSON, separate
// from the agent's mutable directory. Both forget everything on reconnect.
type BotFileStream struct {
	entries map[string]json.RawMessage
	fifo    []fileKey
	bytes   int
}

type fileKey struct {
	hash string
	size int
}

func fileDigest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Both peers insert only literals, with identical FIFO eviction. Tiny files
// cost about as much as a reference and are always sent verbatim.
func (s *BotFileStream) remember(key string, size int, raw json.RawMessage) {
	if s.entries == nil {
		s.entries = make(map[string]json.RawMessage)
	}
	for len(s.fifo) >= 2*BotMaxFiles || s.bytes+size > MaxFrame {
		old := s.fifo[0]
		s.fifo = s.fifo[1:]
		s.bytes -= old.size
		delete(s.entries, old.hash)
	}
	s.entries[key] = raw
	s.bytes += size
	s.fifo = append(s.fifo, fileKey{key, size})
}

// Pack sends each file as a literal or a digest of an earlier literal.
// Other fields pass through, including those added by newer peers.
func (s *BotFileStream) Pack(c Command) (Frame, error) {
	f := Frame{Type: CommandFrame, Command: &c}
	if c.Kind != BotTurnStartKind {
		return f, nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(c.Args, &args); err != nil {
		return Frame{}, err
	}
	if len(args["files"]) == 0 || args["container"] != nil {
		return f, nil
	}
	var files []json.RawMessage
	if err := json.Unmarshal(args["files"], &files); err != nil {
		return Frame{}, err
	}
	f.Type = botFilesFrame
	replaced := false
	for i, file := range files {
		// jsonb contains spaces. Hash exactly the JSON WriteFrame sends.
		raw, err := json.Marshal(file)
		if err != nil {
			return Frame{}, err
		}
		if len(raw) < minFileLiteral || len(raw) > MaxFrame {
			continue
		}
		key := fileDigest(raw)
		if _, ok := s.entries[key]; ok {
			replaced = true
			files[i] = json.RawMessage(`"` + key + `"`)
		} else {
			s.remember(key, len(raw), nil)
		}
	}
	if !replaced {
		return f, nil
	}
	return f, replaceFiles(&c, args, files)
}

// Restore before handing anything to the runner. On a missing or corrupt
// reference the caller reconnects: ordinary replay starts with full files.
func (s *BotFileStream) restore(c *Command) error {
	if c == nil || c.Kind != BotTurnStartKind {
		return errors.New("unexpected bot files frame")
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(c.Args, &args); err != nil {
		return err
	}
	var files []json.RawMessage
	if err := json.Unmarshal(args["files"], &files); err != nil {
		return err
	}
	replaced := false
	size := len(c.Args)
	for i, raw := range files {
		if len(raw) > 0 && raw[0] == '"' {
			var key string
			if err := json.Unmarshal(raw, &key); err != nil {
				return err
			}
			file := s.entries[key]
			size += len(file) - len(raw)
			if size > MaxFrame || file == nil || fileDigest(file) != key {
				return errors.New("invalid bot file reference")
			}
			files[i] = file
			replaced = true
		} else if len(raw) >= minFileLiteral && len(raw) <= MaxFrame {
			key := fileDigest(raw)
			if _, ok := s.entries[key]; !ok {
				s.remember(key, len(raw), raw)
			}
		}
	}
	if !replaced {
		return nil
	}
	return replaceFiles(c, args, files)
}

func replaceFiles(c *Command, args map[string]json.RawMessage, files []json.RawMessage) error {
	var err error
	args["files"], err = json.Marshal(files)
	if err != nil {
		return err
	}
	c.Args, err = json.Marshal(args)
	return err
}
