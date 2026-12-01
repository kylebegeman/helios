package app

import (
	"cmp"
	"io"
	"slices"
	"strings"

	"github.com/kylebegeman/helios/internal/manifest"
)

// jobSecrets also protects individual lines of a multiline credential: Docker
// and the operation journal can retain a tail starting halfway through it.
type jobSecrets []string

func selectedJobSecrets(m *manifest.Manifest, w manifest.Workload, extra []string, values map[string]string) jobSecrets {
	names := append(slices.Clone(w.Secrets), extra...)
	if m.InjectsDatabaseURL() {
		names = append(names, DatabaseURLName)
	}
	var protected jobSecrets
	for _, name := range names {
		protected = protected.add(values[name])
	}
	return protected
}

func (s jobSecrets) add(value string) jobSecrets {
	for line := range strings.SplitSeq(value, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" && !slices.Contains(s, line) {
			s = append(s, line)
		}
	}
	return s
}

func (s jobSecrets) text(text string) string {
	if len(s) == 0 || text == "" {
		return text
	}
	var out strings.Builder
	// strings.Builder accepts the entire write.
	_ = s.writer(&out).write(text, true)
	return out.String()
}

type jobOutputError struct {
	cause   error
	message string
}

func (e jobOutputError) Error() string { return e.message }
func (e jobOutputError) Unwrap() error { return e.cause }

func (s jobSecrets) err(err error) error {
	if err != nil {
		if safe := s.text(err.Error()); safe != err.Error() {
			return jobOutputError{err, safe}
		}
	}
	return err
}

// A Docker frame can end anywhere inside a credential. Only retain a suffix
// that could still complete a match, so ordinary binary output and prompts
// with no newline pass through immediately.
type jobOutputWriter struct {
	out     io.Writer
	byFirst map[byte][]string
	pending string
}

func (s jobSecrets) writer(out io.Writer) *jobOutputWriter {
	w := &jobOutputWriter{out: out, byFirst: map[byte][]string{}}
	for _, value := range s {
		w.byFirst[value[0]] = append(w.byFirst[value[0]], value)
	}
	for _, candidates := range w.byFirst {
		slices.SortFunc(candidates, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	}
	return w
}

func (w *jobOutputWriter) Write(p []byte) (int, error) {
	data := w.pending + string(p)
	w.pending = ""
	if err := w.write(data, false); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *jobOutputWriter) flush() error { return w.write(w.pending, true) }

func (w *jobOutputWriter) write(data string, final bool) error {
	start := 0
	for i := 0; i < len(data); {
		matched := 0
		for _, value := range w.byFirst[data[i]] {
			if strings.HasPrefix(data[i:], value) {
				matched = len(value)
				break
			}
			if !final && strings.HasPrefix(value, data[i:]) {
				w.pending = strings.Clone(data[i:])
				_, err := io.WriteString(w.out, data[start:i])
				return err
			}
		}
		if matched == 0 {
			i++
			continue
		}
		if _, err := io.WriteString(w.out, data[start:i]); err != nil {
			return err
		}
		if _, err := io.WriteString(w.out, "[redacted]"); err != nil {
			return err
		}
		i += matched
		start = i
	}
	_, err := io.WriteString(w.out, data[start:])
	return err
}
