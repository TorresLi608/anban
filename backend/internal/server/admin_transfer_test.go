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

	// 验证健康记录（含血糖、小便毫升/颜色/性状、疼痛诱因、肿瘤标志物各项数值）导出完整
	healthRecords := []careRecord{
		{
			ID:     "bg-1",
			Kind:   "bloodGlucose",
			At:     "2026-12-02T08:00:00",
			Fields: map[string]string{"bloodGlucose": "5.6", "note": "空腹"},
		},
		{
			ID:   "u-1",
			Kind: "urine",
			At:   "2026-12-02T09:00:00",
			Fields: map[string]string{
				"status":     `["正常"]`,
				"volume":     "250",
				"color":      `["浅黄"]`,
				"appearance": `["清澈"]`,
			},
		},
		{
			ID:   "tm-1",
			Kind: "tumorMarker",
			At:   "2026-12-02T10:00:00",
			Fields: map[string]string{
				"hospital": "省肿瘤医院",
				"summary":  "AFP、CEA偏高",
				"markers":  `[{"key":"afp","name":"甲胎蛋白","abbr":"AFP","value":"12.5","unit":"ng/ml","ref":"0–7","status":"high"},{"key":"cea","name":"癌胚抗原","abbr":"CEA","value":"3.1","unit":"ng/mL","ref":"0–5","status":"normal"}]`,
			},
		},
	}

	var buf bytes.Buffer
	writeCategoryCSV(&buf, "health", healthRecords, nil)
	out := buf.String()
	for _, expected := range []string{
		"5.6 mmol/L", "血糖",
		"正常 (250 ml)", "颜色：浅黄；性状：清澈",
		"甲胎蛋白(AFP): 12.5 ng/ml [偏高↑, 参考0–7]",
		"癌胚抗原(CEA): 3.1 ng/mL [正常, 参考0–5]",
		"省肿瘤医院",
	} {
		if !strings.Contains(out, expected) {
			t.Fatalf("health CSV missing %q in:\n%s", expected, out)
		}
	}

	var tmBuf bytes.Buffer
	writeTumorMarkersCSV(&tmBuf, healthRecords)
	tmOut := tmBuf.String()
	for _, expected := range []string{"AFP", "甲胎蛋白", "12.5", "偏高↑", "CEA", "3.1", "正常"} {
		if !strings.Contains(tmOut, expected) {
			t.Fatalf("tumor_markers.csv missing %q in:\n%s", expected, tmOut)
		}
	}

	// 验证行程记录（journeyEntry 继承父级分类并输出当前/历史执行状态）
	journeyRecords := []careRecord{
		{
			ID:   "j-picc",
			Kind: "journey",
			At:   "2026-11-01T09:00:00",
			Fields: map[string]string{
				"category": "picc",
				"last":     "2026-11-01T09:00:00",
				"next":     "2026-11-08T09:00:00",
			},
		},
		{
			ID:   "je-picc-1",
			Kind: "journeyEntry",
			At:   "2026-11-08T10:00:00",
			Fields: map[string]string{
				"journeyId": "j-picc",
				"last":      "2026-11-08T09:00:00",
				"next":      "2099-01-01T09:00:00",
			},
		},
		{
			ID:   "j-chemo",
			Kind: "journey",
			At:   "2026-11-02T09:00:00",
			Fields: map[string]string{
				"category": "chemo",
				"last":     "2026-11-02T09:00:00",
				"next":     "2026-11-23T09:00:00",
			},
		},
	}

	var jBuf bytes.Buffer
	writeCategoryCSV(&jBuf, "journey", journeyRecords, nil)
	jOut := jBuf.String()
	for _, expected := range []string{"PICC护理", "化疗", "当前生效", "历史记录（已有后续更新）"} {
		if !strings.Contains(jOut, expected) {
			t.Fatalf("journey CSV missing %q in:\n%s", expected, jOut)
		}
	}

	// 验证日期范围筛选及关联依赖补全闭环（医疗资料与行程）
	start, end, err := parseDateRange("2026-12-01", "2026-12-03")
	if err != nil {
		t.Fatalf("parseDateRange failed: %v", err)
	}
	if _, _, err := parseDateRange("2026-12-05", "2026-12-01"); err == nil {
		t.Fatal("expected reversed date range to fail")
	}

	mixed := []careRecord{
		{ID: "f-old", Kind: "folder", At: "2026-10-01T10:00:00", Fields: map[string]string{"title": "旧检查目录"}},
		{ID: "d-old", Kind: "document", At: "2026-10-05T10:00:00", Fields: map[string]string{"title": "十月CT.pdf", "folderId": "f-old", "size": "2048"}},
		{ID: "v-new", Kind: "visit", At: "2026-12-02T09:00:00", Fields: map[string]string{"visitType": "门诊", "title": "十二月复诊", "archiveIds": `["f-old"]`, "reason": "复查评估"}},
		{ID: "d-other", Kind: "document", At: "2026-10-06T10:00:00", Fields: map[string]string{"title": "无关文件.pdf"}},
	}
	filteredMed := filterRecordsByCategoryAndDate(mixed, "medical", start, end)
	if len(filteredMed) != 3 {
		t.Fatalf("expected 3 medical records after closure (visit + linked folder + doc inside folder), got %d", len(filteredMed))
	}
	var mBuf bytes.Buffer
	writeCategoryCSV(&mBuf, "medical", filteredMed, map[string]exportFileMeta{
		"": {},
	})
	mOut := mBuf.String()
	for _, expected := range []string{"十二月复诊", "复查评估", "十月CT.pdf", "2.0 KB", "文件夹：旧检查目录"} {
		if !strings.Contains(mOut, expected) {
			t.Fatalf("medical CSV missing %q in:\n%s", expected, mOut)
		}
	}

	// 验证医疗资料多级文件夹目录分配与同目录重名文件去重
	folderTree := []careRecord{
		{ID: "f-root", Kind: "folder", At: "2026-12-01T10:00:00", Fields: map[string]string{"title": "影像资料"}},
		{ID: "f-sub", Kind: "folder", At: "2026-12-01T10:01:00", Fields: map[string]string{"title": "CT报告", "folderId": "f-root"}},
		{ID: "f-empty", Kind: "folder", At: "2026-12-01T10:02:00", Fields: map[string]string{"title": "空文件夹", "folderId": "f-root"}},
	}
	dirs := resolveMedicalFolderDirs(folderTree)
	if dirs["f-root"] != "files/影像资料" || dirs["f-sub"] != "files/影像资料/CT报告" || dirs["f-empty"] != "files/影像资料/空文件夹" {
		t.Fatalf("unexpected folder dirs: %+v", dirs)
	}
	used := map[string]bool{}
	p1 := buildUniqueZipFilePath(dirs["f-sub"], "胸部CT.pdf", "11111111", used)
	p2 := buildUniqueZipFilePath(dirs["f-sub"], "胸部CT.pdf", "22222222", used)
	if p1 != "files/影像资料/CT报告/胸部CT.pdf" || p2 != "files/影像资料/CT报告/胸部CT_22222222.pdf" {
		t.Fatalf("unexpected unique file paths: %s, %s", p1, p2)
	}
}
