package handlers

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	_ "time/tzdata" // embed tz database so Europe/Berlin always resolves with DST

	"grain_backend/database"
)

const exportBatchSize = 5000

// machineTimezones maps table name prefixes to their timezone locations
// Based on machine installation locations
var machineTimezones = map[string]*time.Location{
	// Germany: real local time from the IANA tz database (CET/CEST, DST-aware)
	"GTPL_108": mustLoadLocation("Europe/Berlin"),
	"GTPL_109": mustLoadLocation("Europe/Berlin"),
	"GTPL_110": mustLoadLocation("Europe/Berlin"),
	"GTPL_111": mustLoadLocation("Europe/Berlin"),
	"GTPL_112": mustLoadLocation("Europe/Berlin"),
	"GTPL_113": mustLoadLocation("Europe/Berlin"),
	"GTPL_115": mustLoadLocation("Europe/Berlin"),
	"GTPL_116": mustLoadLocation("Europe/Berlin"),
	"GTPL_117": mustLoadLocation("Europe/Berlin"),
	"GTPL_119": mustLoadLocation("Europe/Berlin"),
	"GTPL_120": mustLoadLocation("Europe/Berlin"),
	"GTPL_030": mustLoadLocation("Europe/Berlin"),

	// Türkiye (GMT+3)
	"GTPL_061": mustLoadLocation("Europe/Istanbul"),

	// India (GMT+5:30)
	"GTPL_081": mustLoadLocation("Asia/Kolkata"),
	"GTPL_105": mustLoadLocation("Asia/Kolkata"),
	"GTPL_118": mustLoadLocation("Asia/Kolkata"),
	"GTPL_149": mustLoadLocation("Asia/Kolkata"),
	"GTPL_141": mustLoadLocation("Asia/Kolkata"),
	"GTPL_121": mustLoadLocation("Asia/Kolkata"),
	"GTPL_122": mustLoadLocation("Asia/Kolkata"),
	"GTPL_123": mustLoadLocation("Asia/Kolkata"),
	"GTPL_132": mustLoadLocation("Asia/Kolkata"),
	"GTPL_133": mustLoadLocation("Asia/Kolkata"),
	"GTPL_154": mustLoadLocation("Asia/Kolkata"),
	"GTPL_155": mustLoadLocation("Asia/Kolkata"),
	"GTPL_159": mustLoadLocation("Asia/Kolkata"),
	"GTPL_160": mustLoadLocation("Asia/Kolkata"),
	"GTPL_161": mustLoadLocation("Asia/Kolkata"),
	"GTPL_162": mustLoadLocation("Asia/Kolkata"),
	"GTPL_163": mustLoadLocation("Asia/Kolkata"),
	"GTPL_164": mustLoadLocation("Asia/Kolkata"),
	"GTPL_165": mustLoadLocation("Asia/Kolkata"),
	"GTPL_166": mustLoadLocation("Asia/Kolkata"),
	"GTPL_167": mustLoadLocation("Asia/Kolkata"),
	"GTPL_168": mustLoadLocation("Asia/Kolkata"),
	"GTPL_169": mustLoadLocation("Asia/Kolkata"),
	"GTPL_170": mustLoadLocation("Asia/Kolkata"),
	"GTPL_171": mustLoadLocation("Asia/Kolkata"),
	"GTPL_172": mustLoadLocation("Asia/Kolkata"),
	"GTPL_134": mustLoadLocation("Asia/Kolkata"),
	"GTPL_135": mustLoadLocation("Asia/Kolkata"),
	"GTPL_139": mustLoadLocation("Asia/Kolkata"),
	"GTPL_142": mustLoadLocation("Asia/Kolkata"),
	"GTPL_143": mustLoadLocation("Asia/Kolkata"),
	"GTPL_144": mustLoadLocation("Asia/Kolkata"),
	"GTPL_145": mustLoadLocation("Asia/Kolkata"),
	"GTPL_148": mustLoadLocation("Asia/Kolkata"),

	// Sri Lanka (UTC+5:30 same as IST)
	"GTPL_136": mustLoadLocation("Asia/Colombo"),

	// Indonesia (GMT+7)
	"GTPL_124": mustLoadLocation("Asia/Jakarta"),

	// Philippines (GMT+8)
	"GTPL_156": mustLoadLocation("Asia/Manila"),
	"GTPL_157": mustLoadLocation("Asia/Manila"),
	"GTPL_173": mustLoadLocation("Asia/Manila"),

	// Thailand (GMT+7)
	"GTPL_137": mustLoadLocation("Asia/Bangkok"),
	"GTPL_138": mustLoadLocation("Asia/Bangkok"),

	// Default for kabo
	"kabo": mustLoadLocation("Asia/Kolkata"),
}

// sourceTZ is the timezone the database physically stores timestamps in.
// The data collectors write wall-clock IST into DATETIME columns (verified on
// GTPL_081: a report downloaded at 12:21 IST showed 17:51 when this was UTC).
// Exports read the raw wall clock in this zone, then convert to each machine's
// local timezone.
var sourceTZ = mustLoadLocation("Asia/Kolkata")

// dbTimeToLocal converts a DATETIME scanned by the driver into the machine's
// timezone. The DSN uses loc=UTC, so the driver labels the stored wall clock as
// UTC; re-read that wall clock in sourceTZ before converting.
func dbTimeToLocal(v time.Time, machineTZ *time.Location) time.Time {
	src := time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), sourceTZ)
	return src.In(machineTZ)
}

func mustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		// Fallback to fixed offset if timezone DB not available
		switch name {
		case "Europe/Berlin":
			return time.FixedZone("CET", 2*60*60)
		case "Europe/Istanbul":
			return time.FixedZone("TRT", 3*60*60)
		case "Asia/Kolkata":
			return time.FixedZone("IST", 5*60*60+30*60)
		case "Asia/Colombo":
			return time.FixedZone("SLT", 5*60*60+30*60)
		case "Asia/Jakarta":
			return time.FixedZone("WIB", 7*60*60)
		case "Asia/Bangkok":
			return time.FixedZone("ICT", 7*60*60)
		case "Asia/Manila":
			return time.FixedZone("PHT", 8*60*60)
		default:
			return time.UTC
		}
	}
	return loc
}

// getTimezoneForTable returns the timezone for a given table name
func getTimezoneForTable(table string) *time.Location {
	// Extract machine prefix like "GTPL_145" from table name like "GTPL_145_GT_450T_S7_1200"
	parts := strings.Split(table, "_")
	if len(parts) >= 2 {
		prefix := parts[0] + "_" + parts[1]
		if loc, ok := machineTimezones[prefix]; ok {
			return loc
		}
	}

	// Check lowercase prefix (e.g., "gtpl_122_s7_1200_01")
	lower := strings.ToLower(table)
	if strings.HasPrefix(lower, "gtpl_") && len(parts) >= 2 {
		prefix := "GTPL_" + parts[1]
		if loc, ok := machineTimezones[prefix]; ok {
			return loc
		}
	}

	// Check kabo
	if strings.HasPrefix(lower, "kabo") {
		return machineTimezones["kabo"]
	}

	return time.UTC
}

// HandleExportCSV exports table data as a CSV file (Excel-compatible)
// Fetches data in batches to avoid OOM on low-memory servers
// Skips duplicate rows where data columns (excluding id/timestamp) are identical
// Converts timestamps to the machine's local timezone
// Also emails the CSV to configured receivers in the background
// Query params: table, fromDate, toDate (defaults to last 3 days)
func HandleExportCSV(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error": "Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	// Downloads are an export path for machine data, so they carry the same
	// authorization requirement as the read APIs (S-02).
	table, authorized := resolveTable(w, r)
	if !authorized {
		return
	}

	release, ok := acquireExportSlot(w)
	if !ok {
		return
	}
	defer release()

	// Default to last 3 days if no dates provided
	fromDate := r.URL.Query().Get("fromDate")
	toDate := r.URL.Query().Get("toDate")

	if fromDate == "" {
		fromDate = time.Now().AddDate(0, 0, -3).Format("2006-01-02")
	}
	if toDate == "" {
		toDate = time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	}
	fromDate, toDate = normalizeDateRange(fromDate, toDate)

	// Detect timestamp column for this table
	tsCol := getTimestampColumn(r.Context(), table)

	// Get the timezone for this machine
	machineTZ := getTimezoneForTable(table)

	// First get columns from a single row
	colQuery := "SELECT * FROM `" + table + "` LIMIT 1"
	colRows, err := database.SafeQueryContext(r.Context(), colQuery)
	if err != nil {
		log.Printf("Export columns error: %v", err)
		http.Error(w, `{"error": "Database error"}`, http.StatusInternalServerError)
		return
	}
	allColumns, err := colRows.Columns()
	colRows.Close()
	if err != nil {
		log.Printf("Export columns error: %v", err)
		http.Error(w, `{"error": "Database error"}`, http.StatusInternalServerError)
		return
	}

	// Apply kabu column order if available
	columns, colSourceIndices := applyColumnOrder(table, allColumns)

	// Identify timestamp column indices and data columns for dedup
	tsColNames := map[string]bool{
		"created_at": true, "created_on": true, "CreatedAt": true, "CreatedOn": true,
		"updated_at": true, "updated_on": true, "UpdatedAt": true, "UpdatedOn": true,
		"timestamp": true, "Timestamp": true, "DateTime": true, "datetime": true,
		"date_time": true, "Date": true, "date": true, "time": true,
	}

	skipCols := map[string]bool{
		"id": true, "ID": true, "Id": true,
	}
	for k, v := range tsColNames {
		skipCols[k] = v
	}

	// Track which column indices are timestamps (for timezone conversion)
	tsColIndices := map[int]bool{}
	dataColIndices := []int{}
	for i, col := range columns {
		if tsColNames[col] {
			tsColIndices[i] = true
		}
		if !skipCols[col] {
			dataColIndices = append(dataColIndices, i)
		}
	}

	// Set headers for CSV download
	filename := fmt.Sprintf("%s_%s_to_%s.csv", table, fromDate, toDate)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))

	// BOM for Excel to recognize UTF-8
	bom := []byte{0xEF, 0xBB, 0xBF}

	// Write to both HTTP response and a buffer (for email attachment)
	var emailBuf bytes.Buffer
	emailBuf.Write(bom)
	w.Write(bom)

	// Create CSV writers for both response and email buffer
	multiWriter := io.MultiWriter(w, &emailBuf)
	writer := csv.NewWriter(multiWriter)

	// Write header row
	writer.Write(columns)
	writer.Flush()

	// Find the timestamp column index in the source (allColumns) for 2-min spacing
	tsSourceIdx := -1
	for i, col := range allColumns {
		if col == tsCol {
			tsSourceIdx = i
			break
		}
	}

	// Track previous row's data columns to skip duplicates
	prevDataKey := ""
	var prevTimestamp time.Time
	offset := 0

	// Fetch in batches to avoid loading everything into memory.
	// If the table has no recognized timestamp column, fall back to id-only paging.
	for {
		var query string
		var queryArgs []interface{}
		if tsCol == "" {
			query = fmt.Sprintf("SELECT * FROM `%s` ORDER BY id DESC LIMIT %d OFFSET %d",
				table, exportBatchSize, offset)
		} else {
			query = fmt.Sprintf("SELECT * FROM `%s` WHERE `%s` >= ? AND `%s` <= ? ORDER BY id DESC LIMIT %d OFFSET %d",
				table, tsCol, tsCol, exportBatchSize, offset)
			queryArgs = []interface{}{fromDate, toDate}
		}

		rows, err := database.SafeQueryContext(r.Context(), query, queryArgs...)
		if err != nil {
			// Headers/rows are already streamed, so the HTTP status cannot be
			// changed. Emit a visible marker row so the downloaded file is
			// self-evidently incomplete instead of silently truncated.
			log.Printf("ERROR: export truncated for %s at offset %d: %v", table, offset, err)
			writer.Write([]string{"EXPORT_INCOMPLETE", fmt.Sprintf("database error after %d rows: %v", offset, err)})
			writer.Flush()
			break
		}

		rowCount := 0
		scanErr := false
		values := make([]interface{}, len(allColumns))
		valuePtrs := make([]interface{}, len(allColumns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		for rows.Next() {
			rowCount++
			if err := rows.Scan(valuePtrs...); err != nil {
				log.Printf("ERROR: export scan failed for %s at offset %d: %v", table, offset, err)
				scanErr = true
				break
			}

			// Extract only the export columns.
			// Timestamps are stored in IST (sourceTZ) and converted to the
			// machine's local timezone for display.
			row := make([]string, len(columns))

			// Create a map of all values for fault detection
			allValuesMap := make(map[string]interface{})
			for i, col := range allColumns {
				allValuesMap[col] = values[i]
			}

			// Detect fault conditions
			detectedFaultCode := detectFaultConditions(table, allValuesMap)

			for ei, ai := range colSourceIndices {
				val := values[ai]
				colName := columns[ei]

				// Fault-code column: merge the stored code with any detected
				// faults, format each with its description, and never leave blank.
				if colName == "FAULT_CODE" || colName == "Fault_Code1" {
					currentVal := ""
					switch v := val.(type) {
					case []byte:
						currentVal = string(v)
					case string:
						currentVal = v
					}

					seen := map[string]bool{}
					ordered := []string{}
					for _, f := range strings.Split(currentVal, ",") {
						f = strings.TrimSpace(f)
						if f != "" && !seen[f] {
							seen[f] = true
							ordered = append(ordered, f)
						}
					}
					for _, f := range strings.Split(detectedFaultCode, ",") {
						f = strings.TrimSpace(f)
						if f != "" && !seen[f] {
							seen[f] = true
							ordered = append(ordered, f)
						}
					}

					row[ei] = strings.Join(ordered, ",")
					continue
				}

				// Regular value processing
				switch v := val.(type) {
				case []byte:
					if tsColIndices[ei] {
						if t, err := time.ParseInLocation("2006-01-02 15:04:05", string(v), sourceTZ); err == nil {
							row[ei] = t.In(machineTZ).Format("2006-01-02 15:04:05")
						} else {
							row[ei] = string(v)
						}
					} else {
						row[ei] = string(v)
					}
				case time.Time:
					row[ei] = dbTimeToLocal(v, machineTZ).Format("2006-01-02 15:04:05")
				case nil:
					row[ei] = ""
				default:
					row[ei] = fmt.Sprintf("%v", v)
				}
			}

			// Extract row timestamp for 2-minute spacing
			if tsSourceIdx >= 0 {
				var rowTime time.Time
				val := values[tsSourceIdx]
				switch v := val.(type) {
				case time.Time:
					rowTime = v
				case []byte:
					rowTime, _ = time.Parse("2006-01-02 15:04:05", string(v))
				}
				if !prevTimestamp.IsZero() && !rowTime.IsZero() {
					diff := prevTimestamp.Sub(rowTime) // DESC order: prev is newer
					if diff < 2*time.Minute {
						continue
					}
				}
				if !rowTime.IsZero() {
					prevTimestamp = rowTime
				}
			}

			// Build a key from data columns only (exclude id/timestamp)
			dataVals := make([]string, len(dataColIndices))
			for j, idx := range dataColIndices {
				dataVals[j] = row[idx]
			}
			dataKey := strings.Join(dataVals, "|")

			// Skip if data is identical to previous row
			if dataKey == prevDataKey {
				continue
			}
			prevDataKey = dataKey

			writer.Write(row)
		}
		rows.Close()

		// Flush each batch immediately (frees memory)
		writer.Flush()

		if scanErr {
			writer.Write([]string{"EXPORT_INCOMPLETE", fmt.Sprintf("row read error after %d rows", offset)})
			writer.Flush()
			break
		}

		// If we got fewer rows than batch size, we're done
		if rowCount < exportBatchSize {
			break
		}

		offset += exportBatchSize
	}

	// Send email with CSV attachment in background (don't block the response)
	csvCopy := make([]byte, emailBuf.Len())
	copy(csvCopy, emailBuf.Bytes())
	dispatchEmail("csv:"+table, func() { sendCSVEmail(csvCopy, filename, table) })
}
