package buildanalyzer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

var nullTasks = []byte(`"tasks":null`) //nolint:gochecknoglobals // read-only

// WriteJSON writes json.Marshal(r)'s bytes to w, encoding one Task at a time.
func (r Report) WriteJSON(w io.Writer) error {
	rest := r
	rest.Tasks = nil
	encoded, err := json.Marshal(rest)
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}

	if r.Tasks == nil {
		return writeAll(w, encoded)
	}

	before, after, err := splitAtTasks(encoded)
	if err != nil {
		return err
	}

	if err := writeAll(w, before, []byte("[")); err != nil {
		return err
	}
	// One reused buffer: json.Marshal would copy out, and leave as garbage, every Task's bytes.
	var task bytes.Buffer
	enc := json.NewEncoder(&task)
	for i := range r.Tasks {
		task.Reset()
		if i > 0 {
			task.WriteByte(',')
		}
		// A pointer keeps the Task addressable, as a slice element is under json.Marshal(r).
		if err := enc.Encode(&r.Tasks[i]); err != nil {
			return fmt.Errorf("encode task %d: %w", i, err)
		}
		task.Truncate(task.Len() - len("\n"))
		if err := writeAll(w, task.Bytes()); err != nil {
			return err
		}
	}

	return writeAll(w, []byte("]"), after)
}

// Private — splice

// splitAtTasks cuts around the nil tasks value; a quote in a JSON string is escaped, so only a "tasks" key can match, and a nested one is rejected by the count.
func splitAtTasks(encoded []byte) ([]byte, []byte, error) {
	if n := bytes.Count(encoded, nullTasks); n != 1 {
		return nil, nil, fmt.Errorf("encode report: %d %s in the encoded report, want 1", n, nullTasks)
	}

	i := bytes.Index(encoded, nullTasks) + len(nullTasks)

	return encoded[:i-len("null")], encoded[i:], nil
}

func writeAll(w io.Writer, chunks ...[]byte) error {
	for _, c := range chunks {
		if _, err := w.Write(c); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}

	return nil
}
