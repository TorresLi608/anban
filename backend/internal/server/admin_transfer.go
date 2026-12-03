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
	Format     string                    `json:"format"`
	Version    int                       `json:"version"`
	Category   string                    `json:"category"`
	ExportedAt string                    `json:"exportedAt"`
	SourceUser map[string]string         `json:"sourceUser"`
	Records    []careRecord              `json:"records"`
	Files      map[string]exportFileMeta `json:"files"`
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

func countAttachmentRefs(records []careRecord) int {
	seen := map[string]bool{}
	for _, r := range records {
		for _, id := range recordAttachmentIDs(r) {
			seen[id] = true
		}
	}
	return len(seen)
}

// 获取选定用户的三类数据概览
func (c *Server) adminUserSummary(w http.ResponseWriter, r *http.Request, userID, username string) {
	if r.Method != "GET" {
		fail(w, 405, "method not allowed")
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

	var medicalRecs, healthRecs, journeyRecs []careRecord
	var folders, documents, visits, instructions int
	var journeys, entries int
	healthByKind := map[string]int{}

	for _, rec := range m.Data.Records {
		switch {
		case medicalRecordKinds[rec.Kind]:
			medicalRecs = append(medicalRecs, rec)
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
		case healthRecordKinds[rec.Kind]:
			healthRecs = append(healthRecs, rec)
			healthByKind[rec.Kind]++
		case journeyRecordKinds[rec.Kind]:
			journeyRecs = append(journeyRecs, rec)
			switch rec.Kind {
			case "journey":
				journeys++
			case "journeyEntry":
				entries++
			}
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

// 导出指定用户的医疗资料、健康记录或行程为 ZIP 压缩包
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

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))

	m, _, _, _, err := c.loadUserVault(r.Context(), userID)
	if errors.Is(err, errVaultEncrypted) {
		fail(w, 409, err.Error())
		return
	}
	if err != nil {
		fail(w, 500, "读取用户仓库失败："+err.Error())
		return
	}

	kinds := categoryKinds(category)
	filtered := []careRecord{}
	for _, rec := range m.Data.Records {
		if kinds[rec.Kind] {
			filtered = append(filtered, rec)
		}
	}

	// 收集所有引用的附件并下载原文件
	type loadedFile struct {
		Meta  exportFileMeta
		Bytes []byte
	}
	loadedFiles := map[string]loadedFile{}
	usedPaths := map[string]bool{}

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
			if _, exists := loadedFiles[attachID]; exists {
				continue
			}
			rawRef, ok := m.Files[attachID]
			if !ok {
				continue
			}
			ref, err := parseRemoteAttachmentRef(rawRef)
			if err != nil {
				continue
			}
			data, dbName, contentType, err := c.readAttachmentBytes(r.Context(), userID, ref)
			if errors.Is(err, errVaultEncrypted) {
				fail(w, 409, err.Error())
				return
			}
			if err != nil {
				fail(w, 502, fmt.Sprintf("读取附件 %s 失败：%s", attachID, err.Error()))
				return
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
			shortID := attachID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			zipPath := "files/" + shortID + "_" + filename
			for suffix := 1; usedPaths[zipPath]; suffix++ {
				zipPath = fmt.Sprintf("files/%s_%d_%s", shortID, suffix, filename)
			}
			usedPaths[zipPath] = true
			loadedFiles[attachID] = loadedFile{
				Meta: exportFileMeta{
					Path:        zipPath,
					Filename:    filename,
					ContentType: contentType,
					Size:        int64(len(data)),
				},
				Bytes: data,
			}
		}
	}

	pkg := exportPackage{
		Format:     transferFormatName,
		Version:    1,
		Category:   category,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		SourceUser: map[string]string{
			"id":       userID,
			"username": username,
		},
		Records: filtered,
		Files:   map[string]exportFileMeta{},
	}
	for id, item := range loadedFiles {
		pkg.Files[id] = item.Meta
	}

	// 在内存中构建标准 ZIP（若需写入 HTTP 响应，流式写入 zip.Writer 到 w）
	downloadName := fmt.Sprintf("anban-%s-%s-%s.zip", username, category, time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(downloadName)))
	w.WriteHeader(200)

	zw := zip.NewWriter(w)
	defer zw.Close()

	// 1. manifest.json
	if mf, err := zw.Create("manifest.json"); err == nil {
		enc := json.NewEncoder(mf)
		enc.SetIndent("", "  ")
		_ = enc.Encode(pkg)
	}

	// 2. records.csv（含 UTF-8 BOM 方便 Excel 直接打开阅读）
	if csvEntry, err := zw.Create("records.csv"); err == nil {
		_, _ = csvEntry.Write([]byte("\xEF\xBB\xBF"))
		writeCategoryCSV(csvEntry, category, filtered, loadedFilesMapMeta(pkg.Files))
	}

	// 3. README.txt
	if readme, err := zw.Create("README.txt"); err == nil {
		_, _ = fmt.Fprintf(readme, "安伴管理端数据导出包\n用户账号：%s\n导出分类：%s\n记录条数：%d\n附件数量：%d\n导出时间：%s\n\n说明：\n1. manifest.json 与 files/ 目录用于安伴管理端导入恢复，请勿破坏其结构。\n2. records.csv 为可读表格汇总，可直接用 Excel 或 WPS 打开查看。\n",
			username, categoryTitle(category), len(filtered), len(loadedFiles), time.Now().Format("2006-01-02 15:04:05"))
	}

	// 4. 原始附件二进制文件
	ids := make([]string, 0, len(loadedFiles))
	for id := range loadedFiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		item := loadedFiles[id]
		hdr := &zip.FileHeader{
			Name:     item.Meta.Path,
			Method:   zip.Store,
			Modified: time.Now(),
		}
		if entry, err := zw.CreateHeader(hdr); err == nil {
			_, _ = entry.Write(item.Bytes)
		}
	}
}

func loadedFilesMapMeta(files map[string]exportFileMeta) map[string]exportFileMeta {
	if files == nil {
		return map[string]exportFileMeta{}
	}
	return files
}

func writeCategoryCSV(w io.Writer, category string, records []careRecord, files map[string]exportFileMeta) {
	cw := csv.NewWriter(w)
	defer cw.Flush()

	sorted := append([]careRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].At > sorted[j].At })

	switch category {
	case "medical":
		_ = cw.Write([]string{"ID", "类型", "记录时间", "标题/内容", "医院/科室/医生", "关联标识", "附件文件", "备注"})
		for _, r := range sorted {
			title := r.Fields["title"]
			if title == "" && r.Kind == "instruction" {
				title = r.Fields["content"]
			}
			org := strings.TrimSpace(strings.Join([]string{r.Fields["hospital"], r.Fields["department"], r.Fields["doctor"]}, " "))
			rel := r.Fields["folderId"]
			if r.Kind == "visit" {
				rel = r.Fields["archiveIds"]
			} else if r.Kind == "instruction" {
				rel = r.Fields["visitId"]
			}
			attName := r.Fields["filename"]
			if meta, ok := files[r.Fields["attachment"]]; ok && meta.Filename != "" {
				attName = meta.Filename
			}
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				r.At,
				title,
				org,
				rel,
				attName,
				r.Fields["note"],
			})
		}
	case "health":
		_ = cw.Write([]string{"ID", "指标类型", "记录时间", "数值/状态", "补充详情", "附件/图片数", "备注"})
		for _, r := range sorted {
			val, extra := summarizeHealthRecord(r)
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				r.At,
				val,
				extra,
				strconv.Itoa(len(recordAttachmentIDs(r))),
				r.Fields["note"],
			})
		}
	case "journey":
		_ = cw.Write([]string{"ID", "类型", "行程分类", "记录时间", "上次执行", "下次执行", "周期", "给药次数", "所属行程ID", "图片数", "备注"})
		for _, r := range sorted {
			_ = cw.Write([]string{
				r.ID,
				transferKindLabels[r.Kind],
				r.Fields["category"],
				r.At,
				r.Fields["last"],
				r.Fields["next"],
				r.Fields["cycle"],
				r.Fields["doseNumber"],
				r.Fields["journeyId"],
				strconv.Itoa(len(recordAttachmentIDs(r))),
				r.Fields["note"],
			})
		}
	}
}

func summarizeHealthRecord(r careRecord) (string, string) {
	switch r.Kind {
	case "weight":
		return r.Fields["weight"] + " kg", r.Fields["food"]
	case "temperature":
		return r.Fields["temperature"] + " ℃", ""
	case "heartRate":
		return r.Fields["heartRate"] + " 次/分", ""
	case "bloodOxygen":
		return r.Fields["bloodOxygen"] + " %", ""
	case "bloodGlucose":
		return r.Fields["bloodGlucose"] + " mmol/L", ""
	case "stool":
		return r.Fields["status"], ""
	case "urine":
		extra := strings.TrimSpace(strings.Join([]string{r.Fields["color"], r.Fields["appearance"]}, " "))
		if v := r.Fields["volume"]; v != "" {
			return r.Fields["status"] + " (" + v + " ml)", extra
		}
		return r.Fields["status"], extra
	case "pain":
		return r.Fields["score"] + " 分", strings.Join([]string{r.Fields["location"], r.Fields["type"], r.Fields["relief"]}, " / ")
	case "symptom":
		return r.Fields["name"] + " (" + r.Fields["severity"] + ")", r.Fields["duration"]
	case "tumorMarker":
		return r.Fields["summary"], r.Fields["hospital"]
	case "memory":
		return r.Fields["title"], r.Fields["filename"]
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
