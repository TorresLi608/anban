package server

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseFlexibleTime(t *testing.T) {
	cases := []string{
		"2026-12-03T11:25:00Z",
		"2026-12-03T11:25:00.123456",
		"2026-12-03T11:25:00+08:00",
		"2026-12-03 11:25:00",
		"2026-12-03",
	}
	for _, tc := range cases {
		if _, err := parseFlexibleTime(tc); err != nil {
			t.Fatalf("parseFlexibleTime(%q) failed: %v", tc, err)
		}
	}
	if _, err := parseFlexibleTime("invalid-time"); err == nil {
		t.Fatal("expected error for invalid time")
	}
}

func TestValidateCareRecordAndRelationships(t *testing.T) {
	validRecords := []careRecord{
		{
			ID:     "folder-1",
			Kind:   "folder",
			At:     "2026-12-01T10:00:00.000",
			Fields: map[string]string{"title": "影像资料"},
		},
		{
			ID:   "doc-1",
			Kind: "document",
			At:   "2026-12-01T10:05:00.000",
			Fields: map[string]string{
				"title":      "CT报告.pdf",
				"folderId":   "folder-1",
				"attachment": strings.Repeat("a", 64),
			},
		},
		{
			ID:   "visit-1",
			Kind: "visit",
			At:   "2026-12-01T11:00:00.000",
			Fields: map[string]string{
				"visitType":  "门诊",
				"title":      "复诊",
				"archiveIds": `["doc-1"]`,
			},
		},
		{
			ID:   "inst-1",
			Kind: "instruction",
			At:   "2026-12-01T11:30:00.000",
			Fields: map[string]string{
				"content": "按时服药",
				"visitId": "visit-1",
			},
		},
		{
			ID:     "bg-1",
			Kind:   "bloodGlucose",
			At:     "2026-12-02T08:00:00.000",
			Fields: map[string]string{"bloodGlucose": "5.6"},
		},
		{
			ID:   "urine-1",
			Kind: "urine",
			At:   "2026-12-02T09:00:00.000",
			Fields: map[string]string{
				"status": `["正常"]`,
				"volume": "250",
			},
		},
		{
			ID:   "journey-1",
			Kind: "journey",
			At:   "2026-12-02T10:00:00.000",
			Fields: map[string]string{
				"category": "chemo",
				"last":     "2026-12-01T09:00:00.000",
				"next":     "2026-12-22T09:00:00.000",
			},
		},
		{
			ID:   "entry-1",
			Kind: "journeyEntry",
			At:   "2026-12-02T10:05:00.000",
			Fields: map[string]string{
				"journeyId": "journey-1",
				"last":      "2026-12-01T09:00:00.000",
				"next":      "2026-12-22T09:00:00.000",
			},
		},
	}

	for _, r := range validRecords {
		if err := validateCareRecord(r); err != nil {
			t.Fatalf("expected valid record %s (%s), got error: %v", r.ID, r.Kind, err)
		}
	}
	if err := validateCrossRecordRelationships(validRecords); err != nil {
		t.Fatalf("expected valid relationships, got: %v", err)
	}

	// 验证无效血糖与小便毫升数会被拦截
	if err := validateCareRecord(careRecord{
		ID: "bad-bg", Kind: "bloodGlucose", At: "2026-12-02T08:00:00",
		Fields: map[string]string{"bloodGlucose": "99"},
	}); err == nil {
		t.Fatal("expected out-of-range bloodGlucose to fail")
	}
	if err := validateCareRecord(careRecord{
		ID: "bad-urine", Kind: "urine", At: "2026-12-02T08:00:00",
		Fields: map[string]string{"status": `["正常"]`, "volume": "0"},
	}); err == nil {
		t.Fatal("expected zero urine volume to fail")
	}

	// 验证文件夹循环嵌套与孤儿关联被拦截
	cycleRecords := []careRecord{
		{ID: "f1", Kind: "folder", At: "2026-12-01T10:00:00", Fields: map[string]string{"title": "A", "folderId": "f2"}},
		{ID: "f2", Kind: "folder", At: "2026-12-01T10:00:00", Fields: map[string]string{"title": "B", "folderId": "f1"}},
	}
	if err := validateCrossRecordRelationships(cycleRecords); err == nil {
		t.Fatal("expected folder cycle error")
	}
	orphanEntry := []careRecord{
		{ID: "e1", Kind: "journeyEntry", At: "2026-12-01T10:00:00", Fields: map[string]string{"journeyId": "missing", "last": "2026-12-01T09:00:00", "next": "2026-12-02T09:00:00"}},
	}
	if err := validateCrossRecordRelationships(orphanEntry); err == nil {
		t.Fatal("expected missing journey error")
	}
}

func TestParseRemoteAttachmentRefAndCSV(t *testing.T) {
	id := strings.Repeat("f", 64)
	ref, err := parseRemoteAttachmentRef(json.RawMessage(`"` + id + `"`))
	if err != nil || len(ref.Chunks) != 1 || ref.Chunks[0] != id {
		t.Fatalf("failed to parse string ref: %v", err)
	}
	ref2, err := parseRemoteAttachmentRef(json.RawMessage(`{"chunks":["` + id + `"],"size":1024}`))
	if err != nil || ref2.Size != 1024 {
		t.Fatalf("failed to parse object ref: %v", err)
	}

	var buf bytes.Buffer
	writeCategoryCSV(&buf, "health", []careRecord{
		{
			ID:     "bg-1",
			Kind:   "bloodGlucose",
			At:     "2026-12-02T08:00:00",
			Fields: map[string]string{"bloodGlucose": "5.6", "note": "空腹"},
		},
	}, nil)
	out := buf.String()
	if !strings.Contains(out, "5.6 mmol/L") || !strings.Contains(out, "血糖") {
		t.Fatalf("unexpected CSV output: %s", out)
	}
}
