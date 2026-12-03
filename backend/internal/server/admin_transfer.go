package server

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
)

const (
	transferChunkBytes   = 4 << 20
	maxTransferUpload    = 300 << 20
	maxTransferAttachment = 200 << 20
	maxTransferManifest  = 32 << 20
	transferFormatName   = "anban-admin-export"
)

var errVaultEncrypted = errors.New("该用户的资料仍为旧版加密格式，请用户先在客户端登录一次完成自动迁移")

var medicalRecordKinds = map[string]bool{
	"folder":      true,
	"document":    true,
	"visit":       true,
	"instruction": true,
}

var healthRecordKinds = map[string]bool{
	"weight":       true,
	"temperature":  true,
	"heartRate":    true,
	"bloodOxygen":  true,
	"bloodGlucose": true,
	"stool":        true,
	"urine":        true,
	"pain":         true,
	"symptom":      true,
	"tumorMarker":  true,
	"memory":       true,
}

var journeyRecordKinds = map[string]bool{
	"journey":      true,
	"journeyEntry": true,
}

var validSymptomNames = map[string]bool{
	"黄疸": true, "腹胀": true, "恶心": true, "呕吐": true,
	"食欲差": true, "腹泻": true, "便秘": true, "低烧": true,
	"乏力": true, "睡眠差": true, "体重下降": true, "皮肤瘙痒": true,
}

var transferKindLabels = map[string]string{
	"folder":       "文件夹",
	"document":     "档案",
	"visit":        "看诊记录",
	"instruction":  "医嘱",
	"weight":       "体重",
	"temperature":  "体温",
	"heartRate":    "心率",
	"bloodOxygen":  "血氧",
	"bloodGlucose": "血糖",
	"stool":        "大便",
	"urine":        "小便",
	"pain":         "疼痛",
	"symptom":      "症状",
	"tumorMarker":  "肿瘤标志物",
	"memory":       "随便记一笔",
	"journey":      "化疗及维护行程",
	"journeyEntry": "行程执行记录",
}

type careRecord struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	At     string            `json:"at"`
	Fields map[string]string `json:"fields"`
}

type careDataPayload struct {
	Version  int               `json:"version"`
	Records  []careRecord      `json:"records"`
	Profile  map[string]string `json:"profile"`
	Settings map[string]string `json:"settings"`
}

type vaultManifest struct {
	Data  careDataPayload            `json:"data"`
	Files map[string]json.RawMessage `json:"files"`
}

type remoteAttachmentRef struct {
	Chunks []string `json:"chunks"`
	Size   int64    `json:"size,omitempty"`
	Salt   string   `json:"salt,omitempty"`
}

type exportFileMeta struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
}

type exportPackage struct {
	Format       string                    `json:"format"`
	Version      int                       `json:"version"`
	Category     string                    `json:"category"`
	ExportedAt   string                    `json:"exportedAt"`
	IncludeFiles bool                      `json:"includeFiles,omitempty"`
	DateRange    map[string]string         `json:"dateRange,omitempty"`
	SourceUser   map[string]string         `json:"sourceUser"`
	Records      []careRecord              `json:"records"`
	Files        map[string]exportFileMeta `json:"files"`
}

type uploadedChunkRecord struct {
	ID       string
	MinioKey string
}

func validCategory(category string) bool {
	return category == "medical" || category == "health" || category == "journey"
}

func categoryKinds(category string) map[string]bool {
	switch category {
	case "medical":
		return medicalRecordKinds
	case "health":
		return healthRecordKinds
	case "journey":
		return journeyRecordKinds
	default:
		return nil
	}
}

func categoryTitle(category string) string {
	switch category {
	case "medical":
		return "医疗资料"
	case "health":
		return "健康记录"
	case "journey":
		return "行程"
	default:
		return category
	}
}

func parseFlexibleTime(value string) (time.Time, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return time.Time{}, errors.New("empty time")
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if strings.Contains(layout, "Z") || layout == time.RFC3339Nano || layout == time.RFC3339 {
			if t, err := time.Parse(layout, v); err == nil {
				return t, nil
			}
		} else {
			if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
				return t, nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("无效的时间格式：%s", value)
}

func parseRemoteAttachmentRef(raw json.RawMessage) (remoteAttachmentRef, error) {
	var single string
	if json.Unmarshal(raw, &single) == nil && filePattern.MatchString(single) {
		return remoteAttachmentRef{Chunks: []string{single}}, nil
	}
	var ref remoteAttachmentRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		return remoteAttachmentRef{}, err
	}
	if len(ref.Chunks) == 0 {
		return remoteAttachmentRef{}, errors.New("empty chunks")
	}
	for _, id := range ref.Chunks {
		if !filePattern.MatchString(id) {
			return remoteAttachmentRef{}, errors.New("invalid chunk id")
		}
	}
	return ref, nil
}

func emptyVaultManifest() vaultManifest {
	return vaultManifest{
		Data: careDataPayload{
			Version:  2,
			Records:  []careRecord{},
			Profile:  map[string]string{},
			Settings: map[string]string{},
		},
		Files: map[string]json.RawMessage{},
	}
}

func isEncryptedPayload(raw []byte) bool {
	var envelopeMap map[string]any
	if json.Unmarshal(raw, &envelopeMap) != nil {
		return false
	}
	if ct, ok := envelopeMap["ciphertext"].(string); ok && ct != "" {
		return true
	}
	if alg, ok := envelopeMap["algorithm"].(string); ok && alg == "AES-256-GCM" {
		return true
	}
	return false
}

// 读取用户原始仓库内容，自动展开分块 manifest
func (c *Server) loadUserVault(ctx context.Context, userID string) (vaultManifest, uint64, *time.Time, string, error) {
	var rev uint64
	var updated time.Time
	var raw []byte
	err := c.db.QueryRowContext(ctx, `SELECT revision, updated_at, data FROM anban_vaults WHERE user_id=$1`, userID).Scan(&rev, &updated, &raw)
	if err == sql.ErrNoRows {
		return emptyVaultManifest(), 0, nil, "empty", nil
	}
	if err != nil {
		return vaultManifest{}, 0, nil, "", err
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return emptyVaultManifest(), rev, &updated, "empty", nil
	}
	if isEncryptedPayload(raw) {
		return vaultManifest{}, rev, &updated, "encrypted", errVaultEncrypted
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return vaultManifest{}, rev, &updated, "", err
	}

	// 若 manifest 超过 4MB 被分块存放于 MinIO，则下载并重组
	if manifestRaw, ok := top["manifest"]; ok && string(bytes.TrimSpace(manifestRaw)) != "null" {
		ref, err := parseRemoteAttachmentRef(manifestRaw)
		if err != nil {
			return vaultManifest{}, rev, &updated, "", fmt.Errorf("目录索引无效：%w", err)
		}
		if ref.Salt != "" {
			return vaultManifest{}, rev, &updated, "encrypted", errVaultEncrypted
		}
		bytesData, _, _, err := c.readAttachmentBytes(ctx, userID, ref)
		if err != nil {
			return vaultManifest{}, rev, &updated, "", err
		}
		raw = bytesData
	}

	var m vaultManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return vaultManifest{}, rev, &updated, "", err
	}
	if m.Data.Version == 0 {
		m.Data.Version = 2
	}
	if m.Data.Records == nil {
		m.Data.Records = []careRecord{}
	}
	if m.Data.Profile == nil {
		m.Data.Profile = map[string]string{}
	}
	if m.Data.Settings == nil {
		m.Data.Settings = map[string]string{}
	}
	if m.Files == nil {
		m.Files = map[string]json.RawMessage{}
	}
	for i := range m.Data.Records {
		if m.Data.Records[i].Fields == nil {
			m.Data.Records[i].Fields = map[string]string{}
		}
	}
	return m, rev, &updated, "plain", nil
}

// 读取 MinIO 分块附件并返回完整明文字节及元信息
func (c *Server) readAttachmentBytes(ctx context.Context, userID string, ref remoteAttachmentRef) ([]byte, string, string, error) {
	var total bytes.Buffer
	var firstName, firstType string

	for idx, chunkID := range ref.Chunks {
		var filename, contentType, minioKey string
		var size int64
		err := c.db.QueryRowContext(ctx,
			`SELECT filename, content_type, size, minio_key FROM anban_files WHERE id=$1 AND user_id=$2`,
			chunkID, userID).Scan(&filename, &contentType, &size, &minioKey)
		if err != nil {
			return nil, "", "", fmt.Errorf("附件分块 %s 不存在或不可用", chunkID)
		}
		if idx == 0 {
			firstName = filename
			firstType = contentType
		}
		if minioKey == "" {
			minioKey = userID + "/" + chunkID
		}
		object, err := c.objects.GetObject(ctx, c.bucket, minioKey, minio.GetObjectOptions{})
		if err != nil {
			return nil, "", "", fmt.Errorf("读取 MinIO 附件 %s 失败", chunkID)
		}
		b, readErr := io.ReadAll(io.LimitReader(object, maxFile+1))
		_ = object.Close()
		if readErr != nil || len(b) > maxFile {
			return nil, "", "", fmt.Errorf("读取附件数据 %s 失败", chunkID)
		}
		if isEncryptedPayload(b) {
			return nil, "", "", errVaultEncrypted
		}
		rawBytes := extractRawBytes(b)
		if int64(total.Len()+len(rawBytes)) > maxTransferAttachment {
			return nil, "", "", errors.New("单个附件超过 200 MB 上限")
		}
		total.Write(rawBytes)
	}

	out := total.Bytes()
	if firstType == "" || firstType == "application/octet-stream" {
		firstType = detectContentType(firstName, out)
	}
	return out, firstName, firstType, nil
}

// 将字节分块写入 MinIO 与 anban_files（失败时调用方负责清理 uploaded）
func (c *Server) uploadChunkedBytes(ctx context.Context, userID, filename string, data []byte) (remoteAttachmentRef, []uploadedChunkRecord, error) {
	if len(data) == 0 {
		return remoteAttachmentRef{}, nil, errors.New("不能导入空文件")
	}
	if len(data) > maxTransferAttachment {
		return remoteAttachmentRef{}, nil, errors.New("单个附件超过 200 MB 上限")
	}
	safeName := sanitizeFilename(filename)
	contentType := detectContentType(safeName, data)

	var chunks []string
	var uploaded []uploadedChunkRecord

	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, item := range uploaded {
			_ = c.objects.RemoveObject(cleanCtx, c.bucket, item.MinioKey, minio.RemoveObjectOptions{})
			_, _ = c.db.ExecContext(cleanCtx, `DELETE FROM anban_files WHERE id=$1`, item.ID)
		}
	}

	for offset := 0; offset < len(data); offset += transferChunkBytes {
		end := offset + transferChunkBytes
		if end > len(data) {
			end = len(data)
		}
		part := data[offset:end]
		chunkID := randomID()
		key := userID + "/" + chunkID + "/" + safeName
		putOpts := minio.PutObjectOptions{
			ContentType:        contentType,
			ContentDisposition: fmt.Sprintf("inline; filename=%q", safeName),
		}
		if _, err := c.objects.PutObject(ctx, c.bucket, key, bytes.NewReader(part), int64(len(part)), putOpts); err != nil {
			cleanup()
			return remoteAttachmentRef{}, nil, fmt.Errorf("上传附件到 MinIO 失败：%w", err)
		}
		if _, err := c.db.ExecContext(ctx,
			`INSERT INTO anban_files(id, user_id, filename, content_type, size, minio_key) VALUES($1, $2, $3, $4, $5, $6)`,
			chunkID, userID, safeName, contentType, int64(len(part)), key); err != nil {
			_ = c.objects.RemoveObject(ctx, c.bucket, key, minio.RemoveObjectOptions{})
			cleanup()
			return remoteAttachmentRef{}, nil, fmt.Errorf("保存附件索引失败：%w", err)
		}
		chunks = append(chunks, chunkID)
		uploaded = append(uploaded, uploadedChunkRecord{ID: chunkID, MinioKey: key})
	}

	return remoteAttachmentRef{
		Chunks: chunks,
		Size:   int64(len(data)),
	}, uploaded, nil
}

func (c *Server) cleanupUploadedChunks(items []uploadedChunkRecord) {
	if len(items) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, item := range items {
		_ = c.objects.RemoveObject(ctx, c.bucket, item.MinioKey, minio.RemoveObjectOptions{})
		_, _ = c.db.ExecContext(ctx, `DELETE FROM anban_files WHERE id=$1`, item.ID)
	}
}

func recordPhotos(r careRecord) ([]map[string]string, error) {
	raw := strings.TrimSpace(r.Fields["photos"])
	if raw == "" {
		return nil, nil
	}
	var photos []map[string]string
	if err := json.Unmarshal([]byte(raw), &photos); err != nil {
		return nil, errors.New("图片列表格式无效")
	}
	if len(photos) > 9 {
		return nil, errors.New("每条记录最多包含 9 张图片")
	}
	for _, p := range photos {
		if p["id"] == "" || len(p["id"]) > 100 {
			return nil, errors.New("图片附件标识无效")
		}
	}
	return photos, nil
}

func recordAttachmentIDs(r careRecord) []string {
	seen := map[string]bool{}
	var ids []string
	if att := strings.TrimSpace(r.Fields["attachment"]); att != "" {
		seen[att] = true
		ids = append(ids, att)
	}
	if photos, err := recordPhotos(r); err == nil {
		for _, p := range photos {
			id := strings.TrimSpace(p["id"])
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func parseJSONStringList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{}, nil
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// 列出所有注册用户及其仓库概览
func (c *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		fail(w, 405, "method not allowed")
		return
	}
	rows, err := c.db.QueryContext(r.Context(), `
		SELECT u.id, u.username, u.created_at, v.revision, v.updated_at, v.data
		FROM anban_users u
		LEFT JOIN anban_vaults v ON v.user_id = u.id
		ORDER BY u.created_at DESC`)
	if err != nil {
		fail(w, 503, "读取用户列表失败")
		return
	}
	defer rows.Close()

	type userRow struct {
		ID          string  `json:"id"`
		Username    string  `json:"username"`
		CreatedAt   string  `json:"createdAt"`
		Revision    uint64  `json:"revision"`
		UpdatedAt   *string `json:"updatedAt"`
		VaultStatus string  `json:"vaultStatus"`
		ProfileName string  `json:"profileName,omitempty"`
	}

	users := []userRow{}
	for rows.Next() {
		var id, username string
		var createdAt time.Time
		var rev sql.NullInt64
		var updatedAt sql.NullTime
		var data []byte
		if err := rows.Scan(&id, &username, &createdAt, &rev, &updatedAt, &data); err != nil {
			fail(w, 503, "读取用户列表失败")
			return
		}
		item := userRow{
			ID:        id,
			Username:  username,
			CreatedAt: createdAt.UTC().Format(time.RFC3339),
		}
		if rev.Valid {
			item.Revision = uint64(rev.Int64)
		}
		if updatedAt.Valid {
			formatted := updatedAt.Time.UTC().Format(time.RFC3339)
			item.UpdatedAt = &formatted
		}
		trimmed := bytes.TrimSpace(data)
		switch {
		case len(trimmed) == 0 || string(trimmed) == "null":
			item.VaultStatus = "empty"
		case isEncryptedPayload(trimmed):
			item.VaultStatus = "encrypted"
		default:
			var top map[string]json.RawMessage
			if json.Unmarshal(trimmed, &top) == nil && top["manifest"] != nil && string(bytes.TrimSpace(top["manifest"])) != "null" {
				item.VaultStatus = "chunked"
			} else {
				item.VaultStatus = "plain"
				var m vaultManifest
				if json.Unmarshal(trimmed, &m) == nil {
					item.ProfileName = strings.TrimSpace(m.Data.Profile["name"])
				}
			}
		}
		users = append(users, item)
	}
	if err := rows.Err(); err != nil {
		fail(w, 503, "读取用户列表失败")
		return
	}
	writeJSON(w, 200, map[string]any{"users": users})
}

// 路由分发：/api/v1/admin/users/{id}/(summary|export|import)
func (c *Server) adminUserTransfer(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/users/")
	parts := strings.Split(sub, "/")
	if len(parts) != 2 || !filePattern.MatchString(parts[0]) {
		fail(w, 404, "not found")
		return
	}
	userID, action := parts[0], parts[1]

	var username string
	err := c.db.QueryRowContext(r.Context(), `SELECT username FROM anban_users WHERE id=$1`, userID).Scan(&username)
	if err == sql.ErrNoRows {
		fail(w, 404, "目标用户不存在")
		return
	}
	if err != nil {
		fail(w, 503, "用户查询失败")
		return
	}

	switch action {
	case "summary":
		c.adminUserSummary(w, r, userID, username)
	case "export":
		c.adminUserExport(w, r, userID, username)
	case "import":
		c.adminUserImport(w, r, userID, username)
	default:
		fail(w, 404, "not found")
	}
}

// 解析可选日期筛选参数（YYYY-MM-DD，按本地时区全天覆盖）
func parseDateRange(startStr, endStr string) (time.Time, time.Time, error) {
	var start, end time.Time
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if startStr != "" {
		t, err := time.ParseInLocation("2006-01-02", startStr, time.Local)
		if err != nil {
			return start, end, fmt.Errorf("开始日期格式无效：%s", startStr)
		}
		start = t
	}
	if endStr != "" {
		t, err := time.ParseInLocation("2006-01-02", endStr, time.Local)
		if err != nil {
			return start, end, fmt.Errorf("结束日期格式无效：%s", endStr)
		}
		end = time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 999999999, time.Local)
	}
	if !start.IsZero() && !end.IsZero() && end.Before(start) {
		return start, end, errors.New("结束日期不能早于开始日期")
	}
	return start, end, nil
}

// 按分类与可选日期范围筛选记录，并自动补全医疗资料及行程的关联依赖闭环，确保导出包完整可导入
func filterRecordsByCategoryAndDate(all []careRecord, category string, start, end time.Time) []careRecord {
	kinds := categoryKinds(category)
	hasDateFilter := !start.IsZero() || !end.IsZero()

	inRange := func(r careRecord) bool {
		if !hasDateFilter {
			return true
		}
		t, err := parseFlexibleTime(r.At)
		if err != nil {
			return false
		}
		local := t.In(time.Local)
		if !start.IsZero() && local.Before(start) {
			return false
		}
		if !end.IsZero() && local.After(end) {
			return false
		}
		return true
	}

	byID := make(map[string]careRecord, len(all))
	selected := map[string]bool{}
	for _, r := range all {
		byID[r.ID] = r
		if kinds[r.Kind] && inRange(r) {
			selected[r.ID] = true
		}
	}

	if hasDateFilter {
		switch category {
		case "medical":
			// 递归补全：看诊关联档案/文件夹、文件夹子内容、医嘱关联看诊以及所有祖先文件夹
			changed := true
			for changed {
				changed = false
				for id := range selected {
					r := byID[id]
					switch r.Kind {
					case "folder", "document":
						if pid := strings.TrimSpace(r.Fields["folderId"]); pid != "" {
							if p, ok := byID[pid]; ok && p.Kind == "folder" && !selected[pid] {
								selected[pid] = true
								changed = true
							}
						}
					case "visit":
						if ids, err := parseJSONStringList(r.Fields["archiveIds"]); err == nil {
							for _, aid := range ids {
								if target, ok := byID[aid]; ok && (target.Kind == "folder" || target.Kind == "document") && !selected[aid] {
									selected[aid] = true
									changed = true
								}
							}
						}
					case "instruction":
						if vid := strings.TrimSpace(r.Fields["visitId"]); vid != "" {
							if v, ok := byID[vid]; ok && v.Kind == "visit" && !selected[vid] {
								selected[vid] = true
								changed = true
							}
						}
					}
				}
				// 若看诊关联了整个文件夹，同时补全该文件夹内的子文件夹与档案（与客户端 archiveSelection 规则一致）
				for id := range selected {
					if byID[id].Kind != "visit" {
						continue
					}
					if ids, err := parseJSONStringList(byID[id].Fields["archiveIds"]); err == nil {
						linkedSet := map[string]bool{}
						for _, aid := range ids {
							if byID[aid].Kind == "folder" {
								linkedSet[aid] = true
							}
						}
						for expand := true; expand; {
							expand = false
							for _, rec := range all {
								if (rec.Kind == "folder" || rec.Kind == "document") && linkedSet[strings.TrimSpace(rec.Fields["folderId"])] {
									if !linkedSet[rec.ID] {
										linkedSet[rec.ID] = true
										expand = true
									}
									if !selected[rec.ID] {
										selected[rec.ID] = true
										changed = true
									}
								}
							}
						}
					}
				}
			}
		case "journey":
			for id := range selected {
				r := byID[id]
				if r.Kind == "journeyEntry" {
					if jid := strings.TrimSpace(r.Fields["journeyId"]); jid != "" {
						if j, ok := byID[jid]; ok && j.Kind == "journey" {
							selected[jid] = true
						}
					}
				}
			}
		}
	}

	result := make([]careRecord, 0, len(selected))
	for _, r := range all {
		if selected[r.ID] {
			result = append(result, r)
		}
	}
	return result
}

func countAttachmentRefs(records []careRecord) int {
	seen := map[string]bool{}
	for _, r := range records {
		for _, id := range recordAttachmentIDs(r) {
			seen[id] = true
		}
	}
	return len(seen)
}

// 获取选定用户的三类数据概览（支持按日期范围实时统计）
func (c *Server) adminUserSummary(w http.ResponseWriter, r *http.Request, userID, username string) {
	if r.Method != "GET" {
		fail(w, 405, "method not allowed")
		return
	}
	start, end, err := parseDateRange(r.URL.Query().Get("startDate"), r.URL.Query().Get("endDate"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	m, rev, updated, status, err := c.loadUserVault(r.Context(), userID)
	if errors.Is(err, errVaultEncrypted) {
		var updatedStr *string
		if updated != nil {
			s := updated.UTC().Format(time.RFC3339)
			updatedStr = &s
		}
		writeJSON(w, 200, map[string]any{
			"user":        map[string]string{"id": userID, "username": username},
			"revision":    rev,
			"updatedAt":   updatedStr,
			"vaultStatus": "encrypted",
			"error":       err.Error(),
		})
		return
	}
	if err != nil {
		fail(w, 500, "读取用户仓库失败："+err.Error())
		return
	}

	medicalRecs := filterRecordsByCategoryAndDate(m.Data.Records, "medical", start, end)
	healthRecs := filterRecordsByCategoryAndDate(m.Data.Records, "health", start, end)
	journeyRecs := filterRecordsByCategoryAndDate(m.Data.Records, "journey", start, end)

	var folders, documents, visits, instructions int
	for _, rec := range medicalRecs {
		switch rec.Kind {
		case "folder":
			folders++
		case "document":
			documents++
		case "visit":
			visits++
		case "instruction":
			instructions++
		}
	}

	healthByKind := map[string]int{}
	for _, rec := range healthRecs {
		healthByKind[rec.Kind]++
	}

	var journeys, entries int
	for _, rec := range journeyRecs {
		switch rec.Kind {
		case "journey":
			journeys++
		case "journeyEntry":
			entries++
		}
	}

	var updatedStr *string
	if updated != nil {
		s := updated.UTC().Format(time.RFC3339)
		updatedStr = &s
	}

	writeJSON(w, 200, map[string]any{
		"user":        map[string]string{"id": userID, "username": username},
		"revision":    rev,
		"updatedAt":   updatedStr,
		"vaultStatus": status,
		"profileName": strings.TrimSpace(m.Data.Profile["name"]),
		"medical": map[string]any{
			"total":        len(medicalRecs),
			"folders":      folders,
			"documents":    documents,
			"visits":       visits,
			"instructions": instructions,
			"files":        countAttachmentRefs(medicalRecs),
		},
		"health": map[string]any{
			"total":  len(healthRecs),
			"byKind": healthByKind,
			"files":  countAttachmentRefs(healthRecs),
		},
		"journey": map[string]any{
			"total":    len(journeyRecs),
			"journeys": journeys,
			"entries":  entries,
			"files":    countAttachmentRefs(journeyRecs),
		},
	})
}

type fileDBMeta struct {
	Filename    string
	ContentType string
	Size        int64
	MinioKey    string
}

type exportFilePlan struct {
	AttachID string
	Meta     exportFileMeta
	Chunks   []string
	Keys     []string
}

type exportChunkTask struct {
	FileIdx  int
	ChunkIdx int
	ChunkID  string
	MinioKey string
}

type exportChunkResult struct {
	Data []byte
	Err  error
}

// 直接从 MinIO 拉取单个分块的明文原始字节（带密文校验）
func (c *Server) fetchChunkRawBytes(ctx context.Context, userID, chunkID, minioKey string) ([]byte, error) {
	if minioKey == "" {
		minioKey = userID + "/" + chunkID
	}
	object, err := c.objects.GetObject(ctx, c.bucket, minioKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 MinIO 附件 %s 失败", chunkID)
	}
	b, readErr := io.ReadAll(io.LimitReader(object, maxFile+1))
	_ = object.Close()
	if readErr != nil || len(b) > maxFile {
		return nil, fmt.Errorf("读取附件数据 %s 失败", chunkID)
	}
	if isEncryptedPayload(b) {
		return nil, errVaultEncrypted
	}
	return extractRawBytes(b), nil
}

// 流式导出指定用户的医疗资料、健康记录或行程为 ZIP 压缩包
func (c *Server) adminUserExport(w http.ResponseWriter, r *http.Request, userID, username string) {
	if r.Method != "GET" {
		fail(w, 405, "method not allowed")
		return
	}
	category := r.URL.Query().Get("category")
	if !validCategory(category) {
		fail(w, 400, "无效的导出类别，仅支持 medical、health、journey")
		return
	}
	startStr := strings.TrimSpace(r.URL.Query().Get("startDate"))
	endStr := strings.TrimSpace(r.URL.Query().Get("endDate"))
	start, end, err := parseDateRange(startStr, endStr)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	includeFiles := r.URL.Query().Get("includeFiles") != "0"

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))

	m, _, _, _, err := c.loadUserVault(r.Context(), userID)
	if errors.Is(err, errVaultEncrypted) {
		fail(w, 409, err.Error())
		return
	}
	if err != nil {
		fail(w, 500, "读取用户仓库失败："+err.Error())
		return
	}

	filtered := filterRecordsByCategoryAndDate(m.Data.Records, category, start, end)

	// 仅预加载 PostgreSQL 中的文件元信息，避免提前把全部附件读入内存导致响应卡顿
	dbMetaByChunk := map[string]fileDBMeta{}
	if includeFiles {
		rows, qErr := c.db.QueryContext(r.Context(),
			`SELECT id, filename, content_type, size, minio_key FROM anban_files WHERE user_id=$1`,
			userID)
		if qErr != nil {
			fail(w, 503, "读取附件索引失败")
			return
		}
		for rows.Next() {
			var cid, fn, ct, mk string
			var sz int64
			if rows.Scan(&cid, &fn, &ct, &sz, &mk) == nil {
				dbMetaByChunk[cid] = fileDBMeta{
					Filename:    fn,
					ContentType: ct,
					Size:        sz,
					MinioKey:    mk,
				}
			}
		}
		rows.Close()
	}

	byID := make(map[string]careRecord, len(filtered))
	for _, rec := range filtered {
		byID[rec.ID] = rec
	}
	folderDirs := map[string]string{}
	if category == "medical" {
		folderDirs = resolveMedicalFolderDirs(filtered)
	}

	plans := []exportFilePlan{}
	fileMetaMap := map[string]exportFileMeta{}
	seenAttach := map[string]bool{}
	usedPaths := map[string]bool{}
	var estimatedBytes int64

	if includeFiles {
		for _, rec := range filtered {
			photoNames := map[string]string{}
			if photos, err := recordPhotos(rec); err == nil {
				for _, p := range photos {
					if p["id"] != "" && p["name"] != "" {
						photoNames[p["id"]] = p["name"]
					}
				}
			}
			for _, attachID := range recordAttachmentIDs(rec) {
				if seenAttach[attachID] {
					continue
				}
				seenAttach[attachID] = true

				var ref remoteAttachmentRef
				if rawRef, ok := m.Files[attachID]; ok {
					parsed, pErr := parseRemoteAttachmentRef(rawRef)
					if pErr != nil {
						continue
					}
					if parsed.Salt != "" {
						fail(w, 409, errVaultEncrypted.Error())
						return
					}
					ref = parsed
				} else if filePattern.MatchString(attachID) {
					if _, exists := dbMetaByChunk[attachID]; !exists {
						continue
					}
					ref = remoteAttachmentRef{Chunks: []string{attachID}}
				} else {
					continue
				}

				var chunkKeys []string
				var sumSize int64
				var dbName, dbType string
				for idx, cid := range ref.Chunks {
					meta, exists := dbMetaByChunk[cid]
					if !exists {
						fail(w, 502, fmt.Sprintf("附件分块 %s 索引不存在", cid))
						return
					}
					if idx == 0 {
						dbName = meta.Filename
						dbType = meta.ContentType
					}
					sumSize += meta.Size
					mk := meta.MinioKey
					if mk == "" {
						mk = userID + "/" + cid
					}
					chunkKeys = append(chunkKeys, mk)
				}
				totalSize := ref.Size
				if totalSize <= 0 {
					totalSize = sumSize
				}

				filename := dbName
				if filename == "" {
					filename = rec.Fields["filename"]
				}
				if filename == "" {
					filename = photoNames[attachID]
				}
				if filename == "" {
					filename = attachID + ".bin"
				}
				filename = sanitizeFilename(filename)
				if dbType == "" || dbType == "application/octet-stream" {
					dbType = detectContentType(filename, nil)
				}

				shortID := attachID
				if len(shortID) > 8 {
					shortID = shortID[:8]
				}

				// 医疗资料严格按手机端的文件夹层级放入 files/ 对应子目录，并保留干净原文件名
				zipDir := "files"
				if category == "medical" && rec.Kind == "document" {
					if dir, ok := folderDirs[strings.TrimSpace(rec.Fields["folderId"])]; ok && dir != "" {
						zipDir = dir
					}
				}
				zipPath := buildUniqueZipFilePath(zipDir, filename, shortID, usedPaths)

				meta := exportFileMeta{
					Path:        zipPath,
					Filename:    filename,
					ContentType: dbType,
					Size:        totalSize,
				}
				fileMetaMap[attachID] = meta
				plans = append(plans, exportFilePlan{
					AttachID: attachID,
					Meta:     meta,
					Chunks:   ref.Chunks,
					Keys:     chunkKeys,
				})
				estimatedBytes += totalSize
			}
		}
	}

	sort.Slice(plans, func(i, j int) bool {
		return plans[i].AttachID < plans[j].AttachID
	})

	pkg := exportPackage{
		Format:       transferFormatName,
		Version:      1,
		Category:     category,
		ExportedAt:   time.Now().UTC().Format(time.RFC3339),
		IncludeFiles: includeFiles,
		SourceUser: map[string]string{
			"id":       userID,
			"username": username,
		},
		Records: filtered,
		Files:   fileMetaMap,
	}
	if startStr != "" || endStr != "" {
		pkg.DateRange = map[string]string{
			"startDate": startStr,
			"endDate":   endStr,
		}
	}

	// 先行估算包体积并立即返回 HTTP 响应头，避免前端等待 TTFB 超时或假死
	manifestPayload, _ := json.MarshalIndent(pkg, "", "  ")
	totalEstimated := estimatedBytes + int64(len(manifestPayload)) + 8192

	dateTag := ""
	if startStr != "" || endStr != "" {
		dateTag = "-" + strings.ReplaceAll(startStr, "-", "") + "_" + strings.ReplaceAll(endStr, "-", "")
	}
	downloadName := fmt.Sprintf("anban-%s-%s%s-%s.zip", username, category, dateTag, time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(downloadName)))
	w.Header().Set("X-Export-Estimated-Bytes", strconv.FormatInt(totalEstimated, 10))
	w.Header().Set("X-Export-Total-Records", strconv.Itoa(len(filtered)))
	w.Header().Set("X-Export-Total-Files", strconv.Itoa(len(plans)))
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	rc := http.NewResponseController(w)
	_ = rc.Flush()

	zw := zip.NewWriter(w)
	cleanClose := true
	defer func() {
		if cleanClose {
			_ = zw.Close()
			_ = rc.Flush()
		}
	}()

	// 1. manifest.json
	if mf, err := zw.Create("manifest.json"); err == nil {
		_, _ = mf.Write(manifestPayload)
		_, _ = mf.Write([]byte("\n"))
	}

	// 2. records.csv（含 UTF-8 BOM 方便 Excel 直接打开阅读）
	if csvEntry, err := zw.Create("records.csv"); err == nil {
		_, _ = csvEntry.Write([]byte("\xEF\xBB\xBF"))
		writeCategoryCSV(csvEntry, category, filtered, fileMetaMap)
	}

	// 2.1 若健康记录中包含肿瘤标志物，额外导出肿瘤标志物逐项明细表 tumor_markers.csv
	if category == "health" && hasTumorMarkerRecords(filtered) {
		if tmEntry, err := zw.Create("tumor_markers.csv"); err == nil {
			_, _ = tmEntry.Write([]byte("\xEF\xBB\xBF"))
			writeTumorMarkersCSV(tmEntry, filtered)
		}
	}

	// 3. README.txt
	if readme, err := zw.Create("README.txt"); err == nil {
		dateDesc := "全部时间"
		if startStr != "" || endStr != "" {
			sLabel := startStr
			if sLabel == "" {
				sLabel = "最初"
			}
			eLabel := endStr
			if eLabel == "" {
				eLabel = "至今"
			}
			dateDesc = sLabel + " 至 " + eLabel
		}
		fileModeTip := "包含全部原始附件与图片"
		if !includeFiles {
			fileModeTip = "仅导出清单与表格（未包含原始附件；跨账号迁移请勾选包含原始附件）"
		}
		extraTip := ""
		if category == "health" && hasTumorMarkerRecords(filtered) {
			extraTip = "\n3. tumor_markers.csv 为肿瘤标志物各项检测指标的逐项明细表，方便按指标对比历史变化。\n"
		}
		_, _ = fmt.Fprintf(readme, "安伴管理端数据导出包\n用户账号：%s\n导出分类：%s\n时间范围：%s\n导出模式：%s\n记录条数：%d\n附件数量：%d\n导出时间：%s\n\n说明：\n1. manifest.json 与 files/ 目录用于安伴管理端导入恢复，请勿破坏其结构。\n2. records.csv 为可读表格汇总，可直接用 Excel 或 WPS 打开查看。%s",
			username, categoryTitle(category), dateDesc, fileModeTip, len(filtered), len(plans), time.Now().Format("2006-01-02 15:04:05"), extraTip)
	}
	_ = rc.Flush()

	// 4. 若为医疗资料且包含附件，显式写入所有文件夹目录项（含空文件夹），保持与手机端一致的文件夹树
	if includeFiles && category == "medical" && len(folderDirs) > 0 {
		dirList := make([]string, 0, len(folderDirs))
		for _, dir := range folderDirs {
			dirList = append(dirList, dir+"/")
		}
		sort.Strings(dirList)
		for _, dirEntry := range dirList {
			hdr := &zip.FileHeader{
				Name:     dirEntry,
				Method:   zip.Store,
				Modified: time.Now(),
			}
			hdr.SetMode(fs.ModeDir | 0755)
			_, _ = zw.CreateHeader(hdr)
		}
	}

	// 5. 滑动窗口并发预取 + 流式写入附件到 ZIP（严格保持顺序且内存占用恒定 <= 16 MB）
	if !includeFiles || len(plans) == 0 {
		return
	}

	var tasks []exportChunkTask
	for fileIdx, plan := range plans {
		for chunkIdx, cid := range plan.Chunks {
			tasks = append(tasks, exportChunkTask{
				FileIdx:  fileIdx,
				ChunkIdx: chunkIdx,
				ChunkID:  cid,
				MinioKey: plan.Keys[chunkIdx],
			})
		}
	}

	const maxLookahead = 4
	futures := make([]chan exportChunkResult, len(tasks))
	launch := func(idx int) {
		ch := make(chan exportChunkResult, 1)
		futures[idx] = ch
		go func(t exportChunkTask) {
			data, fErr := c.fetchChunkRawBytes(r.Context(), userID, t.ChunkID, t.MinioKey)
			ch <- exportChunkResult{Data: data, Err: fErr}
		}(tasks[idx])
	}
	for i := 0; i < len(tasks) && i < maxLookahead; i++ {
		launch(i)
	}

	var currentEntry io.Writer
	currentFileIdx := -1
	for i, task := range tasks {
		res := <-futures[i]
		futures[i] = nil
		if i+maxLookahead < len(tasks) {
			launch(i + maxLookahead)
		}
		if res.Err != nil {
			cleanClose = false
			return
		}
		if task.FileIdx != currentFileIdx {
			currentFileIdx = task.FileIdx
			plan := plans[task.FileIdx]
			hdr := &zip.FileHeader{
				Name:     plan.Meta.Path,
				Method:   zip.Store,
				Modified: time.Now(),
			}
			entry, err := zw.CreateHeader(hdr)
			if err != nil {
				cleanClose = false
				return
			}
			currentEntry = entry
		}
		if _, err := currentEntry.Write(res.Data); err != nil {
			cleanClose = false
			return
		}
		_ = rc.Flush()
	}
}

func loadedFilesMapMeta(files map[string]exportFileMeta) map[string]exportFileMeta {
	if files == nil {
		return map[string]exportFileMeta{}
	}
	return files
}

var journeyCategoryLabels = map[string]string{
	"picc":  "PICC护理",
	"port":  "输液港护理",
	"chemo": "化疗",
}

type tumorMarkerItem struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Abbr   string `json:"abbr"`
	Value  string `json:"value"`
	Unit   string `json:"unit"`
	Ref    string `json:"ref"`
	Hint   string `json:"hint"`
	Status string `json:"status"`
}

func parseTumorMarkerItems(raw string) []tumorMarkerItem {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var items []tumorMarkerItem
	if json.Unmarshal([]byte(raw), &items) != nil {
		return nil
	}
	var filled []tumorMarkerItem
	for _, item := range items {
		if strings.TrimSpace(item.Value) != "" || strings.TrimSpace(item.Status) != "" {
			filled = append(filled, item)
		}
	}
	return filled
}

func hasTumorMarkerRecords(records []careRecord) bool {
	for _, r := range records {
		if r.Kind == "tumorMarker" {
			return true
		}
	}
	return false
}

func markerStatusLabel(status string) string {
	switch status {
	case "high":
		return "偏高↑"
	case "low":
		return "偏低↓"
	case "normal":
		return "正常"
	default:
		return ""
	}
}

func formatJSONListOrText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if list, err := parseJSONStringList(raw); err == nil {
		return strings.Join(list, "、")
	}
	return raw
}

func attachmentDisplayNames(r careRecord, files map[string]exportFileMeta) string {
	ids := recordAttachmentIDs(r)
	if len(ids) == 0 {
		return ""
	}
	var names []string
	for _, id := range ids {
		if meta, ok := files[id]; ok && meta.Path != "" {
			names = append(names, meta.Path)
		} else if fn := strings.TrimSpace(r.Fields["filename"]); fn != "" {
			names = append(names, fn)
		} else {
			names = append(names, id)
		}
	}
	return strings.Join(names, "; ")
}

func medicalFolderPath(byID map[string]careRecord, folderID string) string {
	var parts []string
	seen := map[string]bool{}
	cur := strings.TrimSpace(folderID)
	for cur != "" && !seen[cur] {
		seen[cur] = true
		f, ok := byID[cur]
		if !ok || f.Kind != "folder" {
			break
		}
		parts = append([]string{f.Fields["title"]}, parts...)
		cur = strings.TrimSpace(f.Fields["folderId"])
	}
	return strings.Join(parts, " / ")
}

// 为医疗资料中的每个文件夹生成与手机端一致的 files/<文件夹层级> 目录路径（同名同级自动去重）
func resolveMedicalFolderDirs(records []careRecord) map[string]string {
	folders := map[string]careRecord{}
	for _, r := range records {
		if r.Kind == "folder" {
			folders[r.ID] = r
		}
	}
	out := make(map[string]string, len(folders))
	usedDirs := map[string]bool{"files": true}

	var resolve func(id string, visited map[string]bool) string
	resolve = func(id string, visited map[string]bool) string {
		if dir, ok := out[id]; ok {
			return dir
		}
		f, ok := folders[id]
		if !ok || visited[id] {
			return "files"
		}
		visited[id] = true
		parentDir := "files"
		if pid := strings.TrimSpace(f.Fields["folderId"]); pid != "" {
			parentDir = resolve(pid, visited)
		}
		seg := sanitizeFilename(f.Fields["title"])
		candidate := parentDir + "/" + seg
		if usedDirs[candidate] {
			shortID := id
			if len(shortID) > 6 {
				shortID = shortID[:6]
			}
			candidate = fmt.Sprintf("%s/%s_%s", parentDir, seg, shortID)
			for suffix := 2; usedDirs[candidate]; suffix++ {
				candidate = fmt.Sprintf("%s/%s_%s_%d", parentDir, seg, shortID, suffix)
			}
		}
		usedDirs[candidate] = true
		out[id] = candidate
		return candidate
	}

	// 按文件夹 ID 排序确保路径分配确定性
	ids := make([]string, 0, len(folders))
	for id := range folders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		resolve(id, map[string]bool{})
	}
	return out
}

// 优先保留原始文件名，同一文件夹内重名时自动在扩展名前追加唯一标识
func buildUniqueZipFilePath(zipDir, filename, shortID string, usedPaths map[string]bool) string {
	zipPath := zipDir + "/" + filename
	if !usedPaths[zipPath] {
		usedPaths[zipPath] = true
		return zipPath
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	zipPath = fmt.Sprintf("%s/%s_%s%s", zipDir, stem, shortID, ext)
	for suffix := 2; usedPaths[zipPath]; suffix++ {
		zipPath = fmt.Sprintf("%s/%s_%s_%d%s", zipDir, stem, shortID, suffix, ext)
	}
	usedPaths[zipPath] = true
	return zipPath
}

type journeyExportMeta struct {
	CategoryLabel string
	StatusLabel   string
}

// 依据行程及其执行记录关联关系解析中文分类和当前状态
func resolveJourneyMetaMap(records []careRecord, now time.Time) map[string]journeyExportMeta {
	byID := make(map[string]careRecord, len(records))
	entriesByJourney := map[string][]careRecord{}
	for _, r := range records {
		byID[r.ID] = r
		if r.Kind == "journey" {
			entriesByJourney[r.ID] = append(entriesByJourney[r.ID], r)
		}
	}
	for _, r := range records {
		if r.Kind == "journeyEntry" {
			jid := strings.TrimSpace(r.Fields["journeyId"])
			if jid != "" {
				entriesByJourney[jid] = append(entriesByJourney[jid], r)
			}
		}
	}

	latestIDByJourney := map[string]string{}
	for jid, group := range entriesByJourney {
		sort.Slice(group, func(i, j int) bool {
			ti, ei := parseFlexibleTime(group[i].Fields["last"])
			tj, ej := parseFlexibleTime(group[j].Fields["last"])
			if ei == nil && ej == nil && !ti.Equal(tj) {
				return ti.After(tj)
			}
			ai, _ := parseFlexibleTime(group[i].At)
			aj, _ := parseFlexibleTime(group[j].At)
			return ai.After(aj)
		})
		if len(group) > 0 {
			latestIDByJourney[jid] = group[0].ID
		}
	}

	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	computeDueStatus := func(nextRaw string) string {
		nextTime, err := parseFlexibleTime(nextRaw)
		if err != nil {
			return "待确认"
		}
		nextDay := time.Date(nextTime.Year(), nextTime.Month(), nextTime.Day(), 0, 0, 0, 0, now.Location())
		days := int(nextDay.Sub(today).Hours() / 24)
		switch {
		case days < 0:
			return fmt.Sprintf("已逾期 %d 天", -days)
		case days == 0:
			return "今日执行"
		case days == 1:
			return "明天执行"
		default:
			return fmt.Sprintf("距下次还有 %d 天", days)
		}
	}

	out := make(map[string]journeyExportMeta, len(records))
	for _, r := range records {
		rawCat := strings.TrimSpace(r.Fields["category"])
		jid := r.ID
		if r.Kind == "journeyEntry" {
			jid = strings.TrimSpace(r.Fields["journeyId"])
			if parent, ok := byID[jid]; ok {
				rawCat = strings.TrimSpace(parent.Fields["category"])
			}
		}
		catLabel := journeyCategoryLabels[rawCat]
		if catLabel == "" {
			if rawCat != "" {
				catLabel = rawCat
			} else {
				catLabel = "未知分类"
			}
		}

		var statusLabel string
		if latestIDByJourney[jid] == r.ID {
			statusLabel = "当前生效 · " + computeDueStatus(r.Fields["next"])
		} else {
			statusLabel = "历史记录（已有后续更新）"
		}

		out[r.ID] = journeyExportMeta{
			CategoryLabel: catLabel,
			StatusLabel:   statusLabel,
		}
	}
	return out
}

func writeCategoryCSV(w io.Writer, category string, records []careRecord, files map[string]exportFileMeta) {
	cw := csv.NewWriter(w)
	defer cw.Flush()

	sorted := append([]careRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].At > sorted[j].At })

	switch category {
	case "medical":
		byID := make(map[string]careRecord, len(records))
		for _, r := range records {
			byID[r.ID] = r
		}
		_ = cw.Write([]string{
			"ID", "类型", "记录时间", "标题/名称", "分类/看诊类型",
			"医院/科室/医生", "正文/诊疗经过/医嘱内容", "出院时间",
			"所属位置/关联档案/关联看诊", "附件文件", "文件大小", "ZIP内路径", "备注",
		})
		for _, r := range sorted {
			title := r.Fields["title"]
			if title == "" && r.Kind == "document" {
				title = r.Fields["filename"]
			}
			if title == "" && r.Kind == "instruction" {
				title = strings.Split(r.Fields["content"], "\n")[0]
			}
			subType := r.Fields["category"]
			if r.Kind == "visit" {
				subType = r.Fields["visitType"]
			} else if r.Kind == "instruction" && r.Fields["pinned"] == "true" {
				subType = "已置顶"
			}
			org := strings.TrimSpace(strings.Join([]string{r.Fields["hospital"], r.Fields["department"], r.Fields["doctor"]}, " "))

			var detailParts []string
			switch r.Kind {
			case "visit":
				if v := strings.TrimSpace(r.Fields["reason"]); v != "" {
					detailParts = append(detailParts, "就诊/入院原因："+v)
				}
				if v := strings.TrimSpace(r.Fields["findings"]); v != "" {
					detailParts = append(detailParts, "诊疗结果/住院经过："+v)
				}
				if v := strings.TrimSpace(r.Fields["plan"]); v != "" {
					detailParts = append(detailParts, "后续安排："+v)
				}
			case "instruction":
				if v := strings.TrimSpace(r.Fields["content"]); v != "" {
					detailParts = append(detailParts, v)
				}
			}

			var relation string
			switch r.Kind {
			case "folder", "document":
				if p := medicalFolderPath(byID, r.Fields["folderId"]); p != "" {
					relation = "文件夹：" + p
				} else {
					relation = "全部档案根目录"
				}
			case "visit":
				if ids, err := parseJSONStringList(r.Fields["archiveIds"]); err == nil && len(ids) > 0 {
					var names []string
					for _, id := range ids {
						if target, ok := byID[id]; ok {
							name := target.Fields["title"]
							if name == "" {
								name = target.Fields["filename"]
							}
							if name != "" {
								names = append(names, name)
							} else {
								names = append(names, id)
							}
						} else {
							names = append(names, id)
						}
					}
					relation = "关联档案：" + strings.Join(names, "、")
				}
			case "instruction":
				if vid := strings.TrimSpace(r.Fields["visitId"]); vid != "" {
					if v, ok := byID[vid]; ok && v.Fields["title"] != "" {
						relation = "关联看诊：" + v.Fields["title"]
					} else {
						relation = "关联看诊ID：" + vid
					}
				}
			}

			attName := r.Fields["filename"]
			zipPath := ""
			var sizeBytes int64
			if sz, err := strconv.ParseInt(strings.TrimSpace(r.Fields["size"]), 10, 64); err == nil && sz > 0 {
				sizeBytes = sz
			}
			if meta, ok := files[r.Fields["attachment"]]; ok {
				if meta.Filename != "" {
					attName = meta.Filename
				}
				zipPath = meta.Path
				if meta.Size > 0 {
					sizeBytes = meta.Size
				}
			}
			sizeText := ""
			if sizeBytes > 0 {
				if sizeBytes >= 1024*1024 {
					sizeText = fmt.Sprintf("%.2f MB", float64(sizeBytes)/(1024*1024))
				} else {
					sizeText = fmt.Sprintf("%.1f KB", float64(sizeBytes)/1024)
				}
			}
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				r.At,
				title,
				subType,
				org,
				strings.Join(detailParts, "\n"),
				r.Fields["dischargeAt"],
				relation,
				attName,
				sizeText,
				zipPath,
				r.Fields["note"],
			})
		}
	case "health":
		_ = cw.Write([]string{
			"ID", "指标类型", "记录时间", "数值/状态", "完整详情（含肿瘤标志物明细/机构/诱因等）",
			"附件/图片数", "附件文件", "备注",
		})
		for _, r := range sorted {
			val, extra := summarizeHealthRecord(r)
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				r.At,
				val,
				extra,
				strconv.Itoa(len(recordAttachmentIDs(r))),
				attachmentDisplayNames(r, files),
				r.Fields["note"],
			})
		}
	case "journey":
		metaMap := resolveJourneyMetaMap(records, time.Now())
		_ = cw.Write([]string{
			"ID", "记录类型", "行程分类", "执行状态", "记录时间",
			"上次执行", "下次执行", "周期", "给药次数", "所属行程ID",
			"图片数", "附件文件", "备注",
		})
		for _, r := range sorted {
			jm := metaMap[r.ID]
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				jm.CategoryLabel,
				jm.StatusLabel,
				r.At,
				r.Fields["last"],
				r.Fields["next"],
				r.Fields["cycle"],
				r.Fields["doseNumber"],
				r.Fields["journeyId"],
				strconv.Itoa(len(recordAttachmentIDs(r))),
				attachmentDisplayNames(r, files),
				r.Fields["note"],
			})
		}
	}
}

func writeTumorMarkersCSV(w io.Writer, records []careRecord) {
	cw := csv.NewWriter(w)
	defer cw.Flush()

	_ = cw.Write([]string{
		"记录ID", "检测时间", "检验机构/医院", "指标简称", "指标名称",
		"检测值", "单位", "参考范围", "状态", "记录备注",
	})

	sorted := append([]careRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].At > sorted[j].At })

	for _, r := range sorted {
		if r.Kind != "tumorMarker" {
			continue
		}
		items := parseTumorMarkerItems(r.Fields["markers"])
		if len(items) == 0 {
			_ = cw.Write([]string{
				r.ID, r.At, r.Fields["hospital"], "", "",
				r.Fields["summary"], "", "", "", r.Fields["note"],
			})
			continue
		}
		for _, item := range items {
			statusText := markerStatusLabel(item.Status)
			_ = cw.Write([]string{
				r.ID,
				r.At,
				r.Fields["hospital"],
				item.Abbr,
				item.Name,
				item.Value,
				item.Unit,
				item.Ref,
				statusText,
				r.Fields["note"],
			})
		}
	}
}

func summarizeHealthRecord(r careRecord) (string, string) {
	switch r.Kind {
	case "weight":
		var details []string
		if v := strings.TrimSpace(r.Fields["food"]); v != "" {
			details = append(details, "进食："+v)
		}
		if v := strings.TrimSpace(r.Fields["temperature"]); v != "" {
			details = append(details, "体温："+v+" ℃")
		}
		return r.Fields["weight"] + " kg", strings.Join(details, "；")
	case "temperature":
		return r.Fields["temperature"] + " ℃", ""
	case "heartRate":
		return r.Fields["heartRate"] + " 次/分", ""
	case "bloodOxygen":
		status := ""
		if val, err := strconv.ParseFloat(r.Fields["bloodOxygen"], 64); err == nil {
			if val <= 93 {
				status = "预警 ≤93%"
			} else if val < 95 {
				status = "偏低 <95%"
			} else {
				status = "正常"
			}
		}
		return r.Fields["bloodOxygen"] + " %", status
	case "bloodGlucose":
		status := ""
		if val, err := strconv.ParseFloat(r.Fields["bloodGlucose"], 64); err == nil {
			if val < 3.9 {
				status = "偏低 <3.9"
			} else if val > 11.1 {
				status = "偏高 >11.1"
			} else {
				status = "正常"
			}
		}
		return r.Fields["bloodGlucose"] + " mmol/L", status
	case "stool":
		return formatJSONListOrText(r.Fields["status"]), ""
	case "urine":
		statusText := formatJSONListOrText(r.Fields["status"])
		if v := strings.TrimSpace(r.Fields["volume"]); v != "" {
			statusText = statusText + " (" + v + " ml)"
		}
		var details []string
		if c := formatJSONListOrText(r.Fields["color"]); c != "" {
			details = append(details, "颜色："+c)
		}
		if a := formatJSONListOrText(r.Fields["appearance"]); a != "" {
			details = append(details, "性状："+a)
		}
		return statusText, strings.Join(details, "；")
	case "pain":
		var details []string
		if v := strings.TrimSpace(r.Fields["location"]); v != "" {
			details = append(details, "部位："+v)
		}
		if v := strings.TrimSpace(r.Fields["type"]); v != "" {
			details = append(details, "类型："+v)
		}
		if v := strings.TrimSpace(r.Fields["trigger"]); v != "" {
			details = append(details, "出现情况："+v)
		}
		if v := strings.TrimSpace(r.Fields["relief"]); v != "" {
			details = append(details, "缓解情况："+v)
		}
		return r.Fields["score"] + " 分", strings.Join(details, "；")
	case "symptom":
		var details []string
		if v := strings.TrimSpace(r.Fields["duration"]); v != "" {
			details = append(details, "持续："+v)
		}
		if v := strings.TrimSpace(r.Fields["impact"]); v != "" {
			details = append(details, "影响："+v)
		}
		return r.Fields["name"] + " (" + r.Fields["severity"] + ")", strings.Join(details, "；")
	case "tumorMarker":
		items := parseTumorMarkerItems(r.Fields["markers"])
		summary := strings.TrimSpace(r.Fields["summary"])
		if summary == "" && len(items) > 0 {
			summary = fmt.Sprintf("已录入 %d 项指标", len(items))
		}
		var details []string
		if h := strings.TrimSpace(r.Fields["hospital"]); h != "" {
			details = append(details, "机构："+h)
		}
		if len(items) > 0 {
			var itemTexts []string
			for _, item := range items {
				label := item.Name
				if item.Abbr != "" {
					label = item.Name + "(" + item.Abbr + ")"
				}
				valPart := strings.TrimSpace(item.Value + " " + item.Unit)
				var meta []string
				if st := markerStatusLabel(item.Status); st != "" {
					meta = append(meta, st)
				}
				if item.Ref != "" {
					meta = append(meta, "参考"+item.Ref)
				}
				if len(meta) > 0 {
					itemTexts = append(itemTexts, fmt.Sprintf("%s: %s [%s]", label, valPart, strings.Join(meta, ", ")))
				} else {
					itemTexts = append(itemTexts, fmt.Sprintf("%s: %s", label, valPart))
				}
			}
			details = append(details, strings.Join(itemTexts, "；"))
		}
		return summary, strings.Join(details, " | ")
	case "memory":
		title := strings.TrimSpace(r.Fields["title"])
		if title == "" {
			title = "随便记一笔"
		}
		return title, strings.TrimSpace(r.Fields["filename"])
	default:
		return "", ""
	}
}

// 导入医疗资料、健康记录或行程（支持 .zip 导入包或纯 .json 清单）
func (c *Server) adminUserImport(w http.ResponseWriter, r *http.Request, userID, username string) {
	if r.Method != "POST" {
		fail(w, 405, "method not allowed")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Minute))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))

	r.Body = http.MaxBytesReader(w, r.Body, maxTransferUpload+(1<<20))
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			fail(w, 413, "导入文件不能超过 300 MB")
		} else {
			fail(w, 400, "无法解析上传的导入表单")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()

	category := strings.TrimSpace(r.FormValue("category"))
	if !validCategory(category) {
		fail(w, 400, "无效的导入类别，仅支持 medical、health、journey")
		return
	}
	mode := strings.TrimSpace(r.FormValue("mode"))
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		fail(w, 400, "无效的导入模式，仅支持 merge 或 replace")
		return
	}

	files := r.MultipartForm.File["file"]
	if len(files) != 1 {
		fail(w, 400, "请选择一个 .zip 或 .json 导入文件")
		return
	}
	header := files[0]
	if header.Size <= 0 || header.Size > maxTransferUpload {
		fail(w, 400, "导入文件大小无效或超过 300 MB 上限")
		return
	}

	uploadedFile, err := header.Open()
	if err != nil {
		fail(w, 500, "读取上传文件失败")
		return
	}
	defer uploadedFile.Close()

	// 读取文件头魔数判断是否为 ZIP
	magic := make([]byte, 4)
	n, _ := io.ReadFull(uploadedFile, magic)
	if _, err := uploadedFile.Seek(0, io.SeekStart); err != nil {
		fail(w, 500, "读取上传文件失败")
		return
	}

	var pkg exportPackage
	var zipArchive *zip.Reader
	zipEntries := map[string]*zip.File{}

	isZip := n >= 2 && magic[0] == 'P' && magic[1] == 'K'
	if isZip {
		zr, err := zip.NewReader(uploadedFile, header.Size)
		if err != nil {
			fail(w, 400, "ZIP 压缩包格式损坏，无法读取")
			return
		}
		zipArchive = zr
		var manifestFile *zip.File
		for _, entry := range zr.File {
			cleanName := strings.TrimPrefix(filepath.ToSlash(entry.Name), "./")
			if strings.Contains(cleanName, "..") || strings.HasPrefix(cleanName, "/") {
				fail(w, 400, "压缩包包含不安全的路径")
				return
			}
			zipEntries[cleanName] = entry
			if cleanName == "manifest.json" {
				manifestFile = entry
			}
		}
		if manifestFile == nil {
			fail(w, 400, "压缩包缺少 manifest.json")
			return
		}
		if manifestFile.UncompressedSize64 > maxTransferManifest {
			fail(w, 400, "manifest.json 体积过大")
			return
		}
		rc, err := manifestFile.Open()
		if err != nil {
			fail(w, 400, "无法打开 manifest.json")
			return
		}
		rawManifest, readErr := io.ReadAll(io.LimitReader(rc, maxTransferManifest+1))
		_ = rc.Close()
		if readErr != nil || len(rawManifest) > maxTransferManifest {
			fail(w, 400, "读取 manifest.json 失败")
			return
		}
		if err := json.Unmarshal(rawManifest, &pkg); err != nil {
			fail(w, 400, "manifest.json 解析失败，格式无效")
			return
		}
	} else {
		if header.Size > maxTransferManifest {
			fail(w, 400, "JSON 导入文件过大，带附件请使用 ZIP 格式")
			return
		}
		rawJSON, err := io.ReadAll(io.LimitReader(uploadedFile, maxTransferManifest+1))
		if err != nil || len(rawJSON) > maxTransferManifest {
			fail(w, 400, "读取 JSON 文件失败")
			return
		}
		if err := json.Unmarshal(rawJSON, &pkg); err != nil {
			fail(w, 400, "JSON 文件格式无效")
			return
		}
	}

	if pkg.Format != transferFormatName || pkg.Version != 1 {
		fail(w, 400, "不支持的导入文件格式，请使用安伴管理端导出的压缩包或清单")
		return
	}
	if pkg.Category != category {
		fail(w, 400, fmt.Sprintf("文件类别不匹配：上传文件为“%s”，当前操作为“%s”", categoryTitle(pkg.Category), categoryTitle(category)))
		return
	}

	// 读取目标用户当前仓库与版本号
	existingManifest, expectedRev, _, _, err := c.loadUserVault(r.Context(), userID)
	if errors.Is(err, errVaultEncrypted) {
		fail(w, 409, err.Error())
		return
	}
	if err != nil {
		fail(w, 500, "读取目标用户仓库失败："+err.Error())
		return
	}

	kinds := categoryKinds(category)
	importedIDSet := map[string]bool{}
	for i := range pkg.Records {
		rec := &pkg.Records[i]
		if rec.Fields == nil {
			rec.Fields = map[string]string{}
		}
		if !kinds[rec.Kind] {
			fail(w, 400, fmt.Sprintf("记录 %s 类型“%s”不属于%s分类", rec.ID, rec.Kind, categoryTitle(category)))
			return
		}
		if !importedIDSet[rec.ID] {
			importedIDSet[rec.ID] = true
		} else {
			fail(w, 400, fmt.Sprintf("导入包包含重复的记录标识：%s", rec.ID))
			return
		}
		if err := validateCareRecord(*rec); err != nil {
			fail(w, 400, fmt.Sprintf("记录校验失败（%s）：%s", rec.ID, err.Error()))
			return
		}
	}

	// 处理附件上传：为导入包里的所有附件重新在目标用户下生成 MinIO 对象和 anban_files 索引
	rekeyedFiles := map[string]string{}
	newFileRefs := map[string]json.RawMessage{}
	var allUploaded []uploadedChunkRecord

	readZipEntryBytes := func(entryPath string) ([]byte, error) {
		if zipArchive == nil {
			return nil, errors.New("当前为纯 JSON 导入，无法读取压缩包内的附件文件")
		}
		clean := strings.TrimPrefix(filepath.ToSlash(entryPath), "./")
		entry, ok := zipEntries[clean]
		if !ok {
			return nil, fmt.Errorf("压缩包内缺少附件文件：%s", clean)
		}
		if entry.UncompressedSize64 > maxTransferAttachment {
			return nil, fmt.Errorf("附件 %s 超过 200 MB 上限", clean)
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, maxTransferAttachment+1))
		_ = rc.Close()
		if readErr != nil || int64(len(data)) > maxTransferAttachment {
			return nil, fmt.Errorf("读取压缩包附件 %s 失败", clean)
		}
		return data, nil
	}

	importedFileCount := 0
	for i := range pkg.Records {
		rec := &pkg.Records[i]
		attachIDs := recordAttachmentIDs(*rec)
		if len(attachIDs) == 0 {
			continue
		}

		for _, oldID := range attachIDs {
			if _, done := rekeyedFiles[oldID]; done {
				continue
			}
			meta, inPkgFiles := pkg.Files[oldID]
			if inPkgFiles && meta.Path != "" {
				fileBytes, err := readZipEntryBytes(meta.Path)
				if err != nil {
					c.cleanupUploadedChunks(allUploaded)
					fail(w, 400, err.Error())
					return
				}
				filename := meta.Filename
				if filename == "" {
					filename = rec.Fields["filename"]
				}
				if filename == "" {
					filename = filepath.Base(meta.Path)
				}
				newRef, chunks, err := c.uploadChunkedBytes(r.Context(), userID, filename, fileBytes)
				if err != nil {
					c.cleanupUploadedChunks(allUploaded)
					fail(w, 502, err.Error())
					return
				}
				allUploaded = append(allUploaded, chunks...)
				newAttachID := newRef.Chunks[0]
				rekeyedFiles[oldID] = newAttachID
				rawRef, _ := json.Marshal(newRef)
				newFileRefs[newAttachID] = rawRef
				importedFileCount++
			} else if existingRef, ok := existingManifest.Files[oldID]; ok {
				// 同一用户重新导入且未随包携带文件时，保留原有文件引用
				rekeyedFiles[oldID] = oldID
				newFileRefs[oldID] = existingRef
			} else {
				c.cleanupUploadedChunks(allUploaded)
				fail(w, 400, fmt.Sprintf("记录 %s 引用的附件 %s 缺失，无法完成导入", rec.ID, oldID))
				return
			}
		}

		// 将记录中的旧附件 ID 替换为新上传的附件 ID
		if att := strings.TrimSpace(rec.Fields["attachment"]); att != "" {
			if mapped, ok := rekeyedFiles[att]; ok {
				rec.Fields["attachment"] = mapped
			}
		}
		if photos, err := recordPhotos(*rec); err == nil && len(photos) > 0 {
			for idx := range photos {
				oldPhotoID := strings.TrimSpace(photos[idx]["id"])
				if mapped, ok := rekeyedFiles[oldPhotoID]; ok {
					photos[idx]["id"] = mapped
				}
			}
			encodedPhotos, _ := json.Marshal(photos)
			rec.Fields["photos"] = string(encodedPhotos)
		}
	}

	// 合并或替换记录
	var finalRecords []careRecord
	if mode == "replace" {
		for _, rec := range existingManifest.Data.Records {
			if !kinds[rec.Kind] {
				finalRecords = append(finalRecords, rec)
			}
		}
		finalRecords = append(finalRecords, pkg.Records...)
	} else {
		existingByID := map[string]careRecord{}
		for _, rec := range existingManifest.Data.Records {
			existingByID[rec.ID] = rec
		}
		for _, rec := range pkg.Records {
			if prev, exists := existingByID[rec.ID]; exists && !kinds[prev.Kind] {
				c.cleanupUploadedChunks(allUploaded)
				fail(w, 400, fmt.Sprintf("记录标识 %s 在目标用户其他分类（%s）中已存在，无法合并", rec.ID, prev.Kind))
				return
			}
		}
		for _, rec := range existingManifest.Data.Records {
			if !importedIDSet[rec.ID] {
				finalRecords = append(finalRecords, rec)
			}
		}
		finalRecords = append(finalRecords, pkg.Records...)
	}

	// 全局关系一致性校验
	if err := validateCrossRecordRelationships(finalRecords); err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 400, err.Error())
		return
	}

	// 组装最终 files 映射（保留现有其他记录的引用 + 本次新写入的引用）
	finalFiles := map[string]json.RawMessage{}
	for _, rec := range finalRecords {
		for _, attID := range recordAttachmentIDs(rec) {
			if ref, ok := newFileRefs[attID]; ok {
				finalFiles[attID] = ref
			} else if ref, ok := existingManifest.Files[attID]; ok {
				finalFiles[attID] = ref
			}
		}
	}

	finalManifest := vaultManifest{
		Data: careDataPayload{
			Version:  2,
			Records:  finalRecords,
			Profile:  existingManifest.Data.Profile,
			Settings: existingManifest.Data.Settings,
		},
		Files: finalFiles,
	}

	manifestBytes, err := json.Marshal(finalManifest)
	if err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 500, "序列化仓库数据失败")
		return
	}

	var vaultPayload []byte
	if len(manifestBytes) > transferChunkBytes {
		manifestRef, chunks, err := c.uploadChunkedBytes(r.Context(), userID, "manifest.json", manifestBytes)
		if err != nil {
			c.cleanupUploadedChunks(allUploaded)
			fail(w, 502, "上传分块目录索引失败："+err.Error())
			return
		}
		allUploaded = append(allUploaded, chunks...)
		vaultPayload, _ = json.Marshal(map[string]any{
			"manifestId": "manifest-" + randomID()[:24],
			"manifest":   manifestRef,
		})
	} else {
		vaultPayload = manifestBytes
	}

	// 在数据库事务中原子保存，带版本号并发检测
	tx, err := c.db.BeginTx(r.Context(), nil)
	if err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 503, "数据库不可用")
		return
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(r.Context(), `INSERT INTO anban_vaults(user_id) VALUES($1) ON CONFLICT DO NOTHING`, userID); err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 500, "保存用户数据失败")
		return
	}
	var currentRev uint64
	if err := tx.QueryRowContext(r.Context(), `SELECT revision FROM anban_vaults WHERE user_id=$1 FOR UPDATE`, userID).Scan(&currentRev); err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 500, "保存用户数据失败")
		return
	}
	if currentRev != expectedRev {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 409, "导入期间该用户数据已在客户端被修改，请刷新后重试")
		return
	}

	updatedAt := time.Now().UTC()
	newRev := currentRev + 1
	if _, err := tx.ExecContext(r.Context(),
		`UPDATE anban_vaults SET revision=$2, updated_at=$3, data=$4 WHERE user_id=$1`,
		userID, newRev, updatedAt, string(vaultPayload)); err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 500, "写入用户数据失败")
		return
	}
	if err := tx.Commit(); err != nil {
		c.cleanupUploadedChunks(allUploaded)
		fail(w, 500, "提交导入事务失败")
		return
	}

	categoryTotal := 0
	for _, rec := range finalRecords {
		if kinds[rec.Kind] {
			categoryTotal++
		}
	}

	writeJSON(w, 200, map[string]any{
		"ok":                   true,
		"user":                 map[string]string{"id": userID, "username": username},
		"category":             category,
		"mode":                 mode,
		"importedRecords":      len(pkg.Records),
		"totalCategoryRecords": categoryTotal,
		"importedFiles":        importedFileCount,
		"revision":             newRev,
		"updatedAt":            updatedAt.Format(time.RFC3339),
	})
}

func validateCareRecord(r careRecord) error {
	if strings.TrimSpace(r.ID) == "" || len(r.ID) > 100 {
		return errors.New("记录标识无效")
	}
	atTime, err := parseFlexibleTime(r.At)
	if err != nil {
		return err
	}
	if len(r.Fields) > 30 {
		return errors.New("记录字段过多")
	}
	for k, v := range r.Fields {
		if len(k) > 60 || (k != "archiveIds" && len(v) > 10000) {
			return errors.New("记录字段过长")
		}
	}
	if _, err := recordPhotos(r); err != nil {
		return err
	}

	switch r.Kind {
	case "folder":
		title := strings.TrimSpace(r.Fields["title"])
		if title == "" || title == "." || title == ".." || utf8.RuneCountInString(r.Fields["title"]) > 120 {
			return errors.New("文件夹名称无效")
		}
		for _, ch := range r.Fields["title"] {
			if ch == '/' || ch == '\\' || ch < 0x20 {
				return errors.New("文件夹名称包含非法字符")
			}
		}
	case "visit":
		vt := r.Fields["visitType"]
		if vt != "门诊" && vt != "住院" {
			return errors.New("看诊类型必须为门诊或住院")
		}
		if strings.TrimSpace(r.Fields["title"]) == "" {
			return errors.New("请填写看诊名称")
		}
		if dis := strings.TrimSpace(r.Fields["dischargeAt"]); dis != "" {
			end, err := parseFlexibleTime(dis)
			if err != nil || end.Before(atTime) {
				return errors.New("出院时间不能早于入院时间")
			}
		}
		ids, err := parseJSONStringList(r.Fields["archiveIds"])
		if err != nil {
			return errors.New("关联档案列表格式无效")
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				return errors.New("关联档案存在重复")
			}
			seen[id] = true
		}
	case "instruction":
		if strings.TrimSpace(r.Fields["content"]) == "" {
			return errors.New("请填写医嘱内容")
		}
	case "pain":
		score, err := strconv.Atoi(r.Fields["score"])
		if err != nil || score < 0 || score > 10 {
			return errors.New("疼痛分值应为 0–10 的整数")
		}
	case "weight":
		w, err := strconv.ParseFloat(r.Fields["weight"], 64)
		if err != nil || w <= 0 || w > 500 {
			return errors.New("请填写有效体重（kg）")
		}
		if tempRaw := strings.TrimSpace(r.Fields["temperature"]); tempRaw != "" {
			t, err := strconv.ParseFloat(tempRaw, 64)
			if err != nil || t < 30 || t > 45 {
				return errors.New("请核对体温（30–45℃）")
			}
		}
	case "temperature":
		t, err := strconv.ParseFloat(r.Fields["temperature"], 64)
		if err != nil || t < 30 || t > 45 {
			return errors.New("请填写有效体温（30–45℃）")
		}
	case "heartRate":
		hr, err := strconv.Atoi(r.Fields["heartRate"])
		if err != nil || hr < 20 || hr > 250 {
			return errors.New("请填写有效心率（20–250 次/分）")
		}
	case "bloodOxygen":
		o2, err := strconv.ParseFloat(r.Fields["bloodOxygen"], 64)
		if err != nil || o2 < 50 || o2 > 100 {
			return errors.New("请填写有效血氧饱和度（50–100%）")
		}
	case "bloodGlucose":
		bg, err := strconv.ParseFloat(r.Fields["bloodGlucose"], 64)
		if err != nil || bg < 0.5 || bg > 50 {
			return errors.New("请填写有效血糖值（0.5–50 mmol/L）")
		}
	case "stool", "urine":
		status, err := parseJSONStringList(r.Fields["status"])
		if err != nil || len(status) == 0 {
			return errors.New("排便/排尿情况为必填项")
		}
		if r.Kind == "urine" && strings.TrimSpace(r.Fields["volume"]) != "" {
			vol, err := strconv.Atoi(r.Fields["volume"])
			if err != nil || vol <= 0 || vol > 5000 {
				return errors.New("请填写有效排尿量（1–5000 ml）")
			}
		}
	case "symptom":
		sev := r.Fields["severity"]
		if !validSymptomNames[r.Fields["name"]] || (sev != "轻" && sev != "中" && sev != "重") {
			return errors.New("症状名称或程度无效")
		}
	case "tumorMarker":
		markersRaw := strings.TrimSpace(r.Fields["markers"])
		photos, _ := recordPhotos(r)
		if markersRaw == "" && len(photos) == 0 {
			return errors.New("肿瘤标志物数值与化验单图片不能同时为空")
		}
		if markersRaw != "" {
			var decoded []any
			if err := json.Unmarshal([]byte(markersRaw), &decoded); err != nil {
				return errors.New("肿瘤标志物数据格式无效")
			}
		}
	case "journey", "journeyEntry":
		if r.Kind == "journey" {
			cat := r.Fields["category"]
			if cat != "picc" && cat != "port" && cat != "chemo" {
				return errors.New("请选择有效的行程分类")
			}
		}
		if r.Kind == "journeyEntry" && strings.TrimSpace(r.Fields["journeyId"]) == "" {
			return errors.New("行程执行记录缺少所属行程")
		}
		lastTime, err1 := parseFlexibleTime(r.Fields["last"])
		nextTime, err2 := parseFlexibleTime(r.Fields["next"])
		if err1 != nil || err2 != nil || !nextTime.After(lastTime) {
			return errors.New("请填写有效的上次与下次执行时间，下次必须晚于上次")
		}
	}
	return nil
}

func validateCrossRecordRelationships(records []careRecord) error {
	byID := make(map[string]careRecord, len(records))
	for _, r := range records {
		if _, exists := byID[r.ID]; exists {
			return fmt.Errorf("存在重复的记录标识：%s", r.ID)
		}
		byID[r.ID] = r
	}

	for _, r := range records {
		if r.Kind == "folder" || r.Kind == "document" {
			parent := strings.TrimSpace(r.Fields["folderId"])
			visited := map[string]bool{r.ID: true}
			for parent != "" {
				if visited[parent] {
					return errors.New("文件夹存在循环嵌套")
				}
				visited[parent] = true
				folder, ok := byID[parent]
				if !ok || folder.Kind != "folder" {
					return fmt.Errorf("档案/文件夹 %s 的父文件夹 %s 不存在", r.ID, parent)
				}
				parent = strings.TrimSpace(folder.Fields["folderId"])
			}
		}
		if r.Kind == "visit" {
			ids, err := parseJSONStringList(r.Fields["archiveIds"])
			if err != nil {
				return errors.New("看诊记录的关联档案格式无效")
			}
			for _, id := range ids {
				target, ok := byID[id]
				if !ok || (target.Kind != "folder" && target.Kind != "document") {
					return fmt.Errorf("看诊记录 %s 关联的档案 %s 不存在", r.ID, id)
				}
			}
		}
		if r.Kind == "instruction" {
			visitID := strings.TrimSpace(r.Fields["visitId"])
			if visitID != "" {
				target, ok := byID[visitID]
				if !ok || target.Kind != "visit" {
					return fmt.Errorf("医嘱 %s 关联的看诊 %s 不存在", r.ID, visitID)
				}
			}
		}
		if r.Kind == "journeyEntry" {
			jid := strings.TrimSpace(r.Fields["journeyId"])
			target, ok := byID[jid]
			if !ok || target.Kind != "journey" {
				return fmt.Errorf("行程执行记录 %s 关联的行程 %s 不存在", r.ID, jid)
			}
		}
	}
	return nil
}
