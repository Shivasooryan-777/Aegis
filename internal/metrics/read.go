package metrics

import (
	"errors"
	"strconv"
	"strings"
)

// Row is one line with a number.
type Row struct {
	Name    string // of the metric, with _bucket, _sum or _count for a histogram
	Labels  string // as they stand between the brackets
	Counter bool   // it counts since the start, and is not about this moment
	Value   float64
}

// Read takes a text apart that Text has made. The test tools use it to compare
// the counters with the log.
func Read(text []byte) ([]Row, error) {
	var rows []Row
	counts := false
	for line := range strings.Lines(string(text)) {
		line = strings.TrimSuffix(line, "\n")
		if rest, isType := strings.CutPrefix(line, "# TYPE "); isType {
			counts = !strings.HasSuffix(rest, " gauge")
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		at := strings.LastIndexByte(line, ' ')
		if at < 0 {
			return nil, errors.New("a line has no number")
		}
		n, err := strconv.ParseFloat(line[at+1:], 64)
		if err != nil {
			return nil, errors.New("a line does not end with a number")
		}
		name, labels, _ := strings.Cut(strings.TrimSuffix(line[:at], "}"), "{")
		rows = append(rows, Row{name, labels, counts, n})
	}
	return rows, nil
}
