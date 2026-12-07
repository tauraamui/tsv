package clip

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Context is the text model's fixed token length.
const Context = 77

// Tokenizer is CLIP's byte-level BPE, read from a Hugging Face
// tokenizer.json. (Text is lower-cased and its whitespace collapsed; the
// NFC normalisation step is left out, which only matters for decomposed
// accents.) A Tokenizer is not safe for concurrent use.
type Tokenizer struct {
	vocab     map[string]int64
	ranks     map[[2]string]int
	bos, eos  int64
	byteRunes [256]rune
	cache     map[string][]int64
}

var wordRE = regexp.MustCompile(`'s|'t|'re|'ve|'m|'ll|'d|\p{L}+|\p{N}|[^\s\p{L}\p{N}]+`)
var spaceRE = regexp.MustCompile(`\s+`)

func LoadTokenizer(path string) (*Tokenizer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var tj struct {
		Model struct {
			Type   string           `json:"type"`
			Vocab  map[string]int64 `json:"vocab"`
			Merges []any            `json:"merges"`
			Suffix string           `json:"end_of_word_suffix"`
		} `json:"model"`
	}
	if err := json.Unmarshal(b, &tj); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if tj.Model.Type != "BPE" || tj.Model.Suffix != "</w>" {
		return nil, fmt.Errorf("%s: not a CLIP BPE tokenizer", path)
	}
	t := &Tokenizer{vocab: tj.Model.Vocab, ranks: map[[2]string]int{}, cache: map[string][]int64{}}
	for i, m := range tj.Model.Merges {
		var a, b string
		switch m := m.(type) {
		case string: // "a b"
			var ok bool
			a, b, ok = strings.Cut(m, " ")
			if !ok {
				return nil, fmt.Errorf("%s: merge %q", path, m)
			}
		case []any: // ["a", "b"] in newer files
			if len(m) != 2 {
				return nil, fmt.Errorf("%s: merge %v", path, m)
			}
			a, _ = m[0].(string)
			b, _ = m[1].(string)
		}
		t.ranks[[2]string{a, b}] = i
	}
	var ok1, ok2 bool
	t.bos, ok1 = t.vocab["<|startoftext|>"]
	t.eos, ok2 = t.vocab["<|endoftext|>"]
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("%s: no start/end tokens", path)
	}
	// GPT-2's byte-to-character table: printable bytes stand for
	// themselves, the rest are moved up past 255.
	n := 0
	for c := 0; c < 256; c++ {
		if c >= '!' && c <= '~' || c >= 0xa1 && c <= 0xac || c >= 0xae {
			t.byteRunes[c] = rune(c)
		} else {
			t.byteRunes[c] = rune(256 + n)
			n++
		}
	}
	return t, nil
}

// Encode returns the model input for text: start token, BPE tokens, end
// token, padded with zeros to Context (and cut to fit).
func (t *Tokenizer) Encode(text string) []int64 {
	text = strings.ToLower(strings.TrimSpace(spaceRE.ReplaceAllString(text, " ")))
	ids := []int64{t.bos}
	for _, w := range wordRE.FindAllString(text, -1) {
		ids = append(ids, t.word(w)...)
	}
	if len(ids) > Context-1 {
		ids = ids[:Context-1]
	}
	ids = append(ids, t.eos)
	out := make([]int64, Context)
	copy(out, ids)
	return out
}

func (t *Tokenizer) word(w string) []int64 {
	if ids, ok := t.cache[w]; ok {
		return ids
	}
	var parts []string
	for _, c := range []byte(w) {
		parts = append(parts, string(t.byteRunes[c]))
	}
	parts[len(parts)-1] += "</w>"
	for len(parts) > 1 {
		best, at := -1, -1
		for i := 0; i+1 < len(parts); i++ {
			if r, ok := t.ranks[[2]string{parts[i], parts[i+1]}]; ok && (best < 0 || r < best) {
				best, at = r, i
			}
		}
		if at < 0 {
			break
		}
		// Merge every occurrence of the pair, left to right.
		a, b := parts[at], parts[at+1]
		merged := parts[:0:0]
		for i := 0; i < len(parts); i++ {
			if i+1 < len(parts) && parts[i] == a && parts[i+1] == b {
				merged = append(merged, a+b)
				i++
			} else {
				merged = append(merged, parts[i])
			}
		}
		parts = merged
	}
	var ids []int64
	for _, p := range parts {
		if id, ok := t.vocab[p]; ok {
			ids = append(ids, id)
		} else {
			ids = append(ids, t.eos) // unknown; cannot happen with byte-level BPE
		}
	}
	if len(t.cache) < 10000 {
		t.cache[w] = ids
	}
	return ids
}
