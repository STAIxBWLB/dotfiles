package aieval

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

type csvGroup struct {
	index int
	row   int
	meta  map[string]string
}

var decimalCell = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

func csvColumn(name string) reflect.Type {
	switch name {
	case "schema", "run_id", "rerun_of", "cache_state", "started_at", "case_id":
		return reflect.TypeFor[string]()
	case "id", "private":
		return nil
	}
	if field, found := strings.CutPrefix(name, "config."); found {
		return jsonField(reflect.TypeFor[Config](), field)
	}
	return jsonField(reflect.TypeFor[Case](), name)
}

func decodeCSV(data []byte) (Document, error) {
	doc := Document{Schema: Schema, Runs: []Run{}}
	reader := csv.NewReader(bytes.NewReader(data))
	header, err := reader.Read()
	if err != nil {
		return doc, errors.New("missing or malformed evaluation CSV header. Use the dot.ai.eval/v1 header")
	}
	columns := make(map[string]reflect.Type, len(header))
	for _, col := range header {
		if columns[col] != nil {
			return doc, fmt.Errorf("repeated CSV column %s. Include each column once", col)
		}
		t := csvColumn(col)
		if t == nil {
			return doc, errors.New("unknown CSV column. Use dot.ai.eval/v1 column names or a newer dot")
		}
		columns[col] = t
	}
	for _, name := range []string{"schema", "run_id", "case_id", "kind", "status"} {
		if columns[name] == nil {
			return doc, fmt.Errorf("CSV is missing column %s. Add it and retry", name)
		}
	}
	groups := make(map[string]csvGroup)
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return doc, nil
		}
		if err != nil {
			return doc, errors.New("malformed evaluation CSV row. Check quoting and the number of cells")
		}
		line, _ := reader.FieldPos(0)
		if err := addCSVRow(&doc, groups, header, columns, row, line); err != nil {
			return doc, err
		}
	}
}

func addCSVRow(doc *Document, groups map[string]csvGroup, header []string, columns map[string]reflect.Type, row []string, line int) error {
	var run Run
	var observation Case
	metadata := make(map[string]string)
	caseData := make(map[string]any)
	configData := make(map[string]any)
	for i, col := range header {
		cell := row[i]
		switch col {
		case "schema":
			if cell != Schema {
				return fmt.Errorf("unsupported schema at CSV row %d. Use dot.ai.eval/v1 or a newer dot", line)
			}
		case "run_id":
			run.ID = cell
		case "case_id":
			caseData["id"] = cell
		case "rerun_of":
			run.RerunOf = cell
			metadata[col] = cell
		case "cache_state":
			run.CacheState = cell
			metadata[col] = cell
		case "started_at":
			run.StartedAt = cell
			metadata[col] = cell
		default:
			field, config := strings.CutPrefix(col, "config.")
			if config {
				metadata[col] = cell
			}
			if cell == "" {
				continue
			}
			typed, err := csvValue(cell, indirectType(columns[col]).Kind())
			if err != nil {
				return fmt.Errorf("invalid CSV value at row %d, column %s. Use the dot.ai.eval/v1 field type", line, col)
			}
			if config {
				configData[field] = typed
			} else {
				caseData[col] = typed
			}
		}
	}
	if !validID.MatchString(run.ID) {
		return fmt.Errorf("invalid run_id in CSV row %d. Use a lowercase evaluation run ID", line)
	}
	if err := csvObject(caseData, &observation); err != nil {
		return fmt.Errorf("invalid case in CSV row %d. Check its dot.ai.eval/v1 values", line)
	}
	group, exists := groups[run.ID]
	if exists {
		for _, col := range header {
			if metadata[col] != group.meta[col] {
				return fmt.Errorf("run %s differs in column %s at CSV rows %d and %d. Use the same run-level value on both rows", run.ID, col, group.row, line)
			}
		}
		doc.Runs[group.index].Cases = append(doc.Runs[group.index].Cases, observation)
		return nil
	}
	if len(configData) != 0 {
		run.Config = new(Config)
		if err := csvObject(configData, run.Config); err != nil {
			return fmt.Errorf("invalid config in CSV row %d. Check its dot.ai.eval/v1 values", line)
		}
	}
	run.Cases = []Case{observation}
	groups[run.ID] = csvGroup{index: len(doc.Runs), row: line, meta: metadata}
	doc.Runs = append(doc.Runs, run)
	return nil
}

func csvValue(cell string, kind reflect.Kind) (any, error) {
	switch kind {
	case reflect.Int64:
		return strconv.ParseInt(cell, 10, 64)
	case reflect.Float64:
		if !decimalCell.MatchString(cell) {
			return nil, errors.New("expected a decimal number")
		}
		return strconv.ParseFloat(cell, 64)
	case reflect.Slice:
		return strings.Split(cell, ";"), nil
	default:
		return cell, nil
	}
}

func csvObject(fields map[string]any, target any) error {
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}
