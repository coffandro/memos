package files

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"gopkg.in/yaml.v3"
)

// noteMeta is the metadata of one memo as it is kept outside the index
// database: in a note's frontmatter or in the JSON metadata file. A zero
// field means the note does not say, and the memo keeps or defaults it.
type noteMeta struct {
	UID        string        `json:"uid,omitempty" yaml:"uid,omitempty"`
	Creator    string        `json:"creator,omitempty" yaml:"creator,omitempty"`
	Created    time.Time     `json:"created,omitzero" yaml:"created,omitempty"`
	Updated    time.Time     `json:"updated,omitzero" yaml:"updated,omitempty"`
	Visibility string        `json:"visibility,omitempty" yaml:"visibility,omitempty"`
	Pinned     bool          `json:"pinned,omitempty" yaml:"pinned,omitempty"`
	Archived   bool          `json:"archived,omitempty" yaml:"archived,omitempty"`
	Space      string        `json:"space,omitempty" yaml:"space,omitempty"`
	Parent     string        `json:"parent,omitempty" yaml:"parent,omitempty"`
	Location   *noteLocation `json:"location,omitempty" yaml:"location,omitempty"`
}

type noteLocation struct {
	Placeholder string  `json:"placeholder,omitempty" yaml:"placeholder,omitempty"`
	Latitude    float64 `json:"latitude" yaml:"latitude"`
	Longitude   float64 `json:"longitude" yaml:"longitude"`
}

// ownedKeys are the frontmatter keys the driver writes, in the order it writes
// them. Every other key belongs to the user and is kept as it is.
var ownedKeys = []string{"uid", "creator", "created", "updated", "visibility", "pinned", "archived", "space", "parent", "location"}

func isOwnedKey(key string) bool {
	return slices.Contains(ownedKeys, key)
}

// note is a parsed note file.
type note struct {
	// Meta is nil when the note carries no metadata of its own.
	Meta    *noteMeta
	Content string
	// Extra holds the frontmatter keys and values the driver does not own, as
	// alternating key and value nodes.
	Extra []*yaml.Node
}

// errBadFrontmatter marks a note whose frontmatter cannot be read. Such a note
// is left alone until it is fixed, so that rewriting it never loses data.
var errBadFrontmatter = errors.New("unreadable frontmatter")

// splitFrontmatter separates a leading YAML block delimited by "---" lines from
// the body. ok is false when the file has no frontmatter.
func splitFrontmatter(data []byte) (front []byte, body []byte, ok bool) {
	rest, found := bytes.CutPrefix(data, []byte("---\n"))
	if !found {
		if rest, found = bytes.CutPrefix(data, []byte("---\r\n")); !found {
			return nil, data, false
		}
	}
	offset := 0
	for offset <= len(rest) {
		end := bytes.IndexByte(rest[offset:], '\n')
		line := rest[offset:]
		next := len(rest)
		if end >= 0 {
			line = rest[offset : offset+end]
			next = offset + end + 1
		}
		trimmed := strings.TrimRight(string(line), "\r")
		if trimmed == "---" || trimmed == "..." {
			return rest[:offset], rest[next:], true
		}
		if end < 0 {
			break
		}
		offset = next
	}
	return nil, data, false
}

// parseFrontmatterNote reads a note whose metadata lives in its frontmatter.
func parseFrontmatterNote(data []byte) (*note, error) {
	front, body, ok := splitFrontmatter(data)
	if !ok {
		return &note{Content: string(data)}, nil
	}
	n := &note{Content: string(body)}
	var doc yaml.Node
	if err := yaml.Unmarshal(front, &doc); err != nil {
		return nil, errors.Wrap(errBadFrontmatter, err.Error())
	}
	if len(doc.Content) == 0 {
		return n, nil
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return nil, errors.Wrap(errBadFrontmatter, "frontmatter is not a mapping")
	}
	meta := &noteMeta{}
	hasMeta := false
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		if !isOwnedKey(key.Value) {
			n.Extra = append(n.Extra, key, value)
			continue
		}
		hasMeta = true
		if err := decodeOwnedKey(meta, key.Value, value); err != nil {
			return nil, errors.Wrapf(errBadFrontmatter, "%s: %s", key.Value, err.Error())
		}
	}
	if hasMeta {
		n.Meta = meta
	}
	return n, nil
}

func decodeOwnedKey(meta *noteMeta, key string, value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode && (value.Tag == "!!null" || value.Value == "") {
		return nil
	}
	switch key {
	case "uid":
		meta.UID = value.Value
	case "creator":
		meta.Creator = value.Value
	case "visibility":
		meta.Visibility = strings.ToUpper(value.Value)
	case "space":
		meta.Space = value.Value
	case "parent":
		meta.Parent = value.Value
	case "created", "updated":
		t, err := parseTime(value.Value)
		if err != nil {
			return err
		}
		if key == "created" {
			meta.Created = t
		} else {
			meta.Updated = t
		}
	case "pinned":
		return value.Decode(&meta.Pinned)
	case "archived":
		return value.Decode(&meta.Archived)
	case "location":
		location := &noteLocation{}
		if err := value.Decode(location); err != nil {
			return err
		}
		meta.Location = location
	}
	return nil
}

// timeLayouts are the date forms accepted from notes: what the driver writes,
// what Obsidian's date and date-time properties write, and Unix seconds.
var timeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02"}

func parseTime(value string) (time.Time, error) {
	for _, layout := range timeLayouts {
		if t, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return t, nil
		}
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(seconds, 0), nil
	}
	return time.Time{}, errors.Errorf("unrecognized time %q", value)
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// renderFrontmatterNote writes the note with its metadata as frontmatter,
// owned keys first and the user's own keys after them in their order.
func renderFrontmatterNote(n *note) ([]byte, error) {
	mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		mapping.Content = append(mapping.Content, scalar("!!str", key), value)
	}
	if m := n.Meta; m != nil {
		if m.UID != "" {
			add("uid", scalar("!!str", m.UID))
		}
		if m.Creator != "" {
			add("creator", scalar("!!str", m.Creator))
		}
		if !m.Created.IsZero() {
			add("created", scalar("!!timestamp", formatTime(m.Created)))
		}
		if !m.Updated.IsZero() {
			add("updated", scalar("!!timestamp", formatTime(m.Updated)))
		}
		if m.Visibility != "" {
			add("visibility", scalar("!!str", m.Visibility))
		}
		if m.Pinned {
			add("pinned", scalar("!!bool", "true"))
		}
		if m.Archived {
			add("archived", scalar("!!bool", "true"))
		}
		if m.Space != "" {
			add("space", scalar("!!str", m.Space))
		}
		if m.Parent != "" {
			add("parent", scalar("!!str", m.Parent))
		}
		if l := m.Location; l != nil {
			location := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			if l.Placeholder != "" {
				location.Content = append(location.Content, scalar("!!str", "placeholder"), scalar("!!str", l.Placeholder))
			}
			location.Content = append(location.Content,
				scalar("!!str", "latitude"), scalar("!!float", strconv.FormatFloat(l.Latitude, 'f', -1, 64)),
				scalar("!!str", "longitude"), scalar("!!float", strconv.FormatFloat(l.Longitude, 'f', -1, 64)),
			)
			add("location", location)
		}
	}
	mapping.Content = append(mapping.Content, n.Extra...)
	if len(mapping.Content) == 0 {
		return []byte(n.Content), nil
	}

	var buf bytes.Buffer
	buf.WriteString("---\n")
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(mapping); err != nil {
		return nil, errors.Wrap(err, "failed to encode frontmatter")
	}
	if err := encoder.Close(); err != nil {
		return nil, errors.Wrap(err, "failed to encode frontmatter")
	}
	buf.WriteString("---\n")
	buf.WriteString(n.Content)
	return buf.Bytes(), nil
}

func scalar(tag, value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
}
