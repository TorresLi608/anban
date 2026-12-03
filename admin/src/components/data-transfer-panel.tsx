"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import {
  Activity,
  AlertTriangle,
  Calendar,
  CalendarClock,
  CheckCircle2,
  Download,
  FileArchive,
  FolderHeart,
  RefreshCw,
  Search,
  Upload,
  User,
  X,
} from "lucide-react";
import type {
  AdminUser,
  ImportMode,
  TransferCategory,
  TransferImportResult,
  UserTransferSummary,
} from "@/lib/types";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";

const categoryConfigs: Array<{
  key: TransferCategory;
  title: string;
  subtitle: string;
  includes: string;
  icon: typeof FolderHeart;
}> = [
  {
    key: "medical",
    title: "医疗资料",
    subtitle: "文件夹层级、档案原件、看诊记录与医嘱",
    includes: "包含 folder、document（含 MinIO 原件）、visit、instruction",
    icon: FolderHeart,
  },
  {
    key: "health",
    title: "健康记录",
    subtitle: "日常体征指标、肿瘤标志物与随手记",
    includes:
      "包含体重、体温、心率、血氧、血糖、大小便、疼痛、症状、肿标、随手记及关联图片",
    icon: Activity,
  },
  {
    key: "journey",
    title: "行程管理",
    subtitle: "化疗、PICC / 输液港维护周期与执行记录",
    includes: "包含 journey、journeyEntry 及关联图片",
    icon: CalendarClock,
  },
];

const statusLabelMap: Record<
  AdminUser["vaultStatus"],
  { label: string; variant: "default" | "secondary" | "outline" | "destructive" }
> = {
  plain: { label: "已有数据", variant: "secondary" },
  chunked: { label: "大容量数据", variant: "secondary" },
  empty: { label: "空仓库", variant: "outline" },
  encrypted: { label: "旧版加密", variant: "destructive" },
};

function formatTime(value: string | null) {
  if (!value) return "暂无同步";
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) return value;
  return d.toLocaleString("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function formatBytes(bytes: number) {
  if (bytes <= 0) return "0 B";
  if (bytes >= 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  if (bytes >= 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${bytes} B`;
}

function localDateInputValue(date: Date) {
  const y = date.getFullYear();
  const m = String(date.getMonth() + 1).padStart(2, "0");
  const d = String(date.getDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

type CategoryTransferState = {
  exporting: boolean;
  exportLoaded: number;
  exportEstimated: number;
  exportRecords: number;
  exportFiles: number;
  importing: boolean;
  progress: number;
  mode: ImportMode;
  error: string;
  success: string;
};

const defaultCategoryState = (): CategoryTransferState => ({
  exporting: false,
  exportLoaded: 0,
  exportEstimated: 0,
  exportRecords: 0,
  exportFiles: 0,
  importing: false,
  progress: 0,
  mode: "merge",
  error: "",
  success: "",
});

export function DataTransferPanel({
  initialUsers,
}: {
  initialUsers: AdminUser[];
}) {
  const [users] = useState<AdminUser[]>(initialUsers);
  const [query, setQuery] = useState("");
  const [selectedUserId, setSelectedUserId] = useState<string>(
    initialUsers[0]?.id ?? "",
  );
  const [startDate, setStartDate] = useState("");
  const [endDate, setEndDate] = useState("");
  const [includeFiles, setIncludeFiles] = useState(true);
  const [summary, setSummary] = useState<UserTransferSummary | null>(null);
  const [summaryLoading, setSummaryLoading] = useState(false);
  const [summaryError, setSummaryError] = useState("");
  const [refreshTick, setRefreshTick] = useState(0);

  const [catStates, setCatStates] = useState<
    Record<TransferCategory, CategoryTransferState>
  >({
    medical: defaultCategoryState(),
    health: defaultCategoryState(),
    journey: defaultCategoryState(),
  });

  const fileInputRefs = useRef<
    Partial<Record<TransferCategory, HTMLInputElement | null>>
  >({});
  const exportAbortRefs = useRef<
    Partial<Record<TransferCategory, AbortController>>
  >({});

  const dateInvalid =
    Boolean(startDate && endDate) && endDate < startDate;

  const filteredUsers = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return users;
    return users.filter(
      (u) =>
        u.username.toLowerCase().includes(q) ||
        (u.profileName ?? "").toLowerCase().includes(q) ||
        u.id.toLowerCase().includes(q),
    );
  }, [users, query]);

  const selectedUser = useMemo(
    () => users.find((u) => u.id === selectedUserId) ?? null,
    [users, selectedUserId],
  );

  useEffect(() => {
    if (!selectedUserId) return;
    if (startDate && endDate && endDate < startDate) {
      setSummaryError("结束日期不能早于开始日期");
      return;
    }
    const controller = new AbortController();
    async function loadSummary() {
      setSummaryLoading(true);
      setSummaryError("");
      try {
        const params = new URLSearchParams({ userId: selectedUserId });
        if (startDate) params.set("startDate", startDate);
        if (endDate) params.set("endDate", endDate);
        const res = await fetch(`/api/transfer/summary?${params.toString()}`, {
          cache: "no-store",
          signal: controller.signal,
        });
        const body = await res.json();
        if (!res.ok) {
          setSummary(null);
          setSummaryError(body.error || "读取用户数据概览失败");
        } else {
          setSummary(body as UserTransferSummary);
        }
      } catch (err) {
        if ((err as Error).name !== "AbortError") {
          setSummary(null);
          setSummaryError("网络异常，无法读取用户数据概览");
        }
      } finally {
        if (!controller.signal.aborted) {
          setSummaryLoading(false);
        }
      }
    }
    loadSummary();
    return () => controller.abort();
  }, [selectedUserId, startDate, endDate, refreshTick]);

  const updateCatState = (
    cat: TransferCategory,
    patch: Partial<CategoryTransferState>,
  ) => {
    setCatStates((prev) => ({
      ...prev,
      [cat]: { ...prev[cat], ...patch },
    }));
  };

  function handleSelectUser(userId: string) {
    Object.values(exportAbortRefs.current).forEach((ctrl) => ctrl?.abort());
    exportAbortRefs.current = {};
    setSelectedUserId(userId);
    setCatStates({
      medical: defaultCategoryState(),
      health: defaultCategoryState(),
      journey: defaultCategoryState(),
    });
  }

  function applyDatePreset(days: number | "year" | "all") {
    if (days === "all") {
      setStartDate("");
      setEndDate("");
      return;
    }
    const now = new Date();
    const endStr = localDateInputValue(now);
    if (days === "year") {
      setStartDate(`${now.getFullYear()}-01-01`);
      setEndDate(endStr);
      return;
    }
    const start = new Date(now);
    start.setDate(now.getDate() - (days - 1));
    setStartDate(localDateInputValue(start));
    setEndDate(endStr);
  }

  function cancelExport(cat: TransferCategory) {
    exportAbortRefs.current[cat]?.abort();
    delete exportAbortRefs.current[cat];
  }

  async function handleExport(cat: TransferCategory) {
    if (!selectedUserId || dateInvalid) return;
    const controller = new AbortController();
    exportAbortRefs.current[cat] = controller;
    updateCatState(cat, {
      exporting: true,
      exportLoaded: 0,
      exportEstimated: 0,
      exportRecords: 0,
      exportFiles: 0,
      error: "",
      success: "",
    });
    try {
      const params = new URLSearchParams({
        userId: selectedUserId,
        category: cat,
        includeFiles: includeFiles ? "1" : "0",
      });
      if (startDate) params.set("startDate", startDate);
      if (endDate) params.set("endDate", endDate);

      const res = await fetch(`/api/transfer/export?${params.toString()}`, {
        cache: "no-store",
        signal: controller.signal,
      });
      if (!res.ok) {
        const body = await res.json().catch(() => null);
        updateCatState(cat, {
          exporting: false,
          error: body?.error || "导出失败，请稍后重试。",
        });
        return;
      }

      const estimated = Number(
        res.headers.get("X-Export-Estimated-Bytes") || "0",
      );
      const totalRecords = Number(
        res.headers.get("X-Export-Total-Records") || "0",
      );
      const totalFiles = Number(
        res.headers.get("X-Export-Total-Files") || "0",
      );
      updateCatState(cat, {
        exportEstimated: estimated,
        exportRecords: totalRecords,
        exportFiles: totalFiles,
      });

      const chunks: BlobPart[] = [];
      let loaded = 0;
      if (res.body) {
        const reader = res.body.getReader();
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          if (value) {
            chunks.push(value);
            loaded += value.byteLength;
            updateCatState(cat, { exportLoaded: loaded });
          }
        }
      } else {
        const buf = await res.arrayBuffer();
        chunks.push(buf);
        loaded = buf.byteLength;
        updateCatState(cat, { exportLoaded: loaded });
      }

      const blob = new Blob(chunks, { type: "application/zip" });
      const disposition = res.headers.get("Content-Disposition") ?? "";
      const match = /filename\*=UTF-8''([^;]+)/i.exec(disposition);
      const filename = match
        ? decodeURIComponent(match[1])
        : `anban-${selectedUser?.username ?? "user"}-${cat}.zip`;

      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);

      updateCatState(cat, {
        exporting: false,
        success: `已生成并下载 ${filename}（${formatBytes(blob.size)}，${totalRecords} 条记录${includeFiles ? ` / ${totalFiles} 个附件` : " / 仅清单表格"}）`,
      });
    } catch (err) {
      if ((err as Error).name === "AbortError") {
        updateCatState(cat, {
          exporting: false,
          error: "已取消本次导出。",
        });
      } else {
        updateCatState(cat, {
          exporting: false,
          error: "导出请求失败，请检查网络连接。",
        });
      }
    } finally {
      delete exportAbortRefs.current[cat];
    }
  }

  function handleImportFile(cat: TransferCategory, file: File | undefined) {
    if (!file || !selectedUserId) return;
    const input = fileInputRefs.current[cat];
    if (input) input.value = "";

    const lower = file.name.toLowerCase();
    if (!lower.endsWith(".zip") && !lower.endsWith(".json")) {
      updateCatState(cat, { error: "请选择 .zip 导出压缩包或 .json 清单文件。" });
      return;
    }
    if (file.size <= 0 || file.size > 300 * 1024 * 1024) {
      updateCatState(cat, { error: "导入文件大小需在 1B 至 300 MB 之间。" });
      return;
    }

    const mode = catStates[cat].mode;
    const catLabel =
      categoryConfigs.find((c) => c.key === cat)?.title ?? cat;
    if (
      mode === "replace" &&
      !window.confirm(
        `确认以“覆盖模式”导入 ${catLabel} 到用户 ${selectedUser?.username ?? ""}？\n此操作将清空该用户原有的全部${catLabel}记录并替换为导入文件中的数据（其他分类和个人设置不受影响）。`,
      )
    ) {
      return;
    }

    updateCatState(cat, {
      importing: true,
      progress: 0,
      error: "",
      success: "",
    });

    const body = new FormData();
    body.append("category", cat);
    body.append("mode", mode);
    body.append("file", file);

    const xhr = new XMLHttpRequest();
    xhr.open(
      "POST",
      `/api/transfer/import?userId=${encodeURIComponent(selectedUserId)}`,
    );
    xhr.timeout = 600_000;
    xhr.upload.onprogress = (event) => {
      if (event.lengthComputable) {
        updateCatState(cat, {
          progress: Math.round((event.loaded / event.total) * 100),
        });
      }
    };
    const onFailed = (msg: string) =>
      updateCatState(cat, { importing: false, progress: 0, error: msg });
    xhr.onerror = xhr.ontimeout = () =>
      onFailed("上传导入失败，请检查网络或文件大小后重试。");
    xhr.onload = () => {
      try {
        const res = JSON.parse(xhr.responseText);
        if (xhr.status !== 200) {
          onFailed(res?.error || "导入失败，请检查文件内容。");
          return;
        }
        const ok = res as TransferImportResult;
        updateCatState(cat, {
          importing: false,
          progress: 100,
          error: "",
          success: `导入成功：共写入 ${ok.importedRecords} 条记录、${ok.importedFiles} 个附件（当前分类总计 ${ok.totalCategoryRecords} 条，版本 r${ok.revision}）。`,
        });
        setRefreshTick((t) => t + 1);
      } catch {
        onFailed("导入结果解析失败，请稍后重试。");
      }
    };
    xhr.send(body);
  }

  if (users.length === 0) {
    return (
      <Alert>
        <User />
        <AlertTitle>暂无注册用户</AlertTitle>
        <AlertDescription>
          当前系统还没有任何 App 注册账号。待用户在客户端注册账号后，可在此页面选择用户进行数据导出与导入。
        </AlertDescription>
      </Alert>
    );
  }

  const isEncrypted = summary?.vaultStatus === "encrypted";

  return (
    <div className="flex flex-col gap-8">
      {/* 1. 用户选择区 */}
      <section className="rounded-xl border bg-card p-6 shadow-xs">
        <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
          <div>
            <h2 className="text-lg font-semibold">第一步：选择用户</h2>
            <p className="text-xs text-muted-foreground">
              共 {users.length} 个注册账号，支持按账号名或患者称呼筛选
            </p>
          </div>
          <div className="relative w-full sm:w-64">
            <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="搜索账号或称呼…"
              className="pl-9"
              aria-label="搜索用户"
            />
          </div>
        </div>

        {filteredUsers.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">
            未找到匹配“{query}”的用户
          </p>
        ) : (
          <div className="grid max-h-64 gap-2.5 overflow-y-auto pr-1 sm:grid-cols-2 lg:grid-cols-3">
            {filteredUsers.map((u) => {
              const active = u.id === selectedUserId;
              const status = statusLabelMap[u.vaultStatus];
              return (
                <button
                  key={u.id}
                  type="button"
                  onClick={() => handleSelectUser(u.id)}
                  className={`flex flex-col gap-1.5 rounded-lg border p-3.5 text-left transition-colors ${
                    active
                      ? "border-primary bg-secondary/45 ring-2 ring-primary/20"
                      : "border-border bg-background hover:bg-muted/50"
                  }`}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="truncate font-medium text-foreground">
                      {u.username}
                    </span>
                    <Badge variant={status.variant}>{status.label}</Badge>
                  </div>
                  <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
                    <span className="truncate">
                      {u.profileName ? `称呼：${u.profileName}` : "未设置称呼"}
                    </span>
                    <span className="shrink-0">r{u.revision}</span>
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    最近同步：{formatTime(u.updatedAt)}
                  </p>
                </button>
              );
            })}
          </div>
        )}
      </section>

      {/* 2. 当前用户数据概览与三类导出导入 */}
      {selectedUser && (
        <section className="flex flex-col gap-6">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-3">
              <h2 className="text-lg font-semibold">
                第二步：导出 / 导入（{selectedUser.username}）
              </h2>
              {summary?.profileName && (
                <Badge variant="outline">称呼：{summary.profileName}</Badge>
              )}
              {summary && (
                <Badge variant="secondary">版本 r{summary.revision}</Badge>
              )}
            </div>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={summaryLoading}
              onClick={() => setRefreshTick((t) => t + 1)}
            >
              <RefreshCw
                className={summaryLoading ? "animate-spin" : undefined}
                data-icon="inline-start"
              />
              刷新数据概览
            </Button>
          </div>

          {/* 导出时间段筛选与附件选项 */}
          <div className="flex flex-col gap-4 rounded-xl border bg-card p-5 shadow-xs">
            <div className="flex flex-wrap items-center justify-between gap-4">
              <div className="flex items-center gap-2 text-sm font-medium">
                <Calendar className="size-4 text-primary" />
                <span>导出时间范围筛选</span>
                <span className="text-xs font-normal text-muted-foreground">
                  （留空表示导出全部时间；医疗资料与行程会自动补全关联目录和父行程）
                </span>
              </div>
              <div className="flex flex-wrap gap-1.5">
                {[
                  { label: "全部时间", preset: "all" as const },
                  { label: "近 7 天", preset: 7 as const },
                  { label: "近 30 天", preset: 30 as const },
                  { label: "近 3 个月", preset: 90 as const },
                  { label: "今年", preset: "year" as const },
                ].map(({ label, preset }) => (
                  <Button
                    key={label}
                    type="button"
                    size="xs"
                    variant="outline"
                    onClick={() => applyDatePreset(preset)}
                  >
                    {label}
                  </Button>
                ))}
              </div>
            </div>

            <div className="flex flex-wrap items-center justify-between gap-4">
              <div className="flex flex-wrap items-center gap-3">
                <div className="flex items-center gap-2">
                  <label
                    htmlFor="transfer-start-date"
                    className="text-xs text-muted-foreground"
                  >
                    开始日期
                  </label>
                  <Input
                    id="transfer-start-date"
                    type="date"
                    value={startDate}
                    onChange={(e) => setStartDate(e.target.value)}
                    className="h-9 w-40"
                  />
                </div>
                <span className="text-xs text-muted-foreground">至</span>
                <div className="flex items-center gap-2">
                  <label
                    htmlFor="transfer-end-date"
                    className="text-xs text-muted-foreground"
                  >
                    结束日期
                  </label>
                  <Input
                    id="transfer-end-date"
                    type="date"
                    value={endDate}
                    onChange={(e) => setEndDate(e.target.value)}
                    className="h-9 w-40"
                  />
                </div>
                {(startDate || endDate) && (
                  <Button
                    type="button"
                    size="xs"
                    variant="ghost"
                    onClick={() => applyDatePreset("all")}
                  >
                    清除时间筛选
                  </Button>
                )}
              </div>

              <label className="flex cursor-pointer items-center gap-2.5 text-sm">
                <Switch
                  checked={includeFiles}
                  onCheckedChange={setIncludeFiles}
                />
                <span>导出包含原始附件与图片</span>
                <span className="text-xs text-muted-foreground">
                  {includeFiles
                    ? "（完整打包原件，适合备份与跨用户迁移）"
                    : "（仅导出表格与清单，秒级完成）"}
                </span>
              </label>
            </div>
          </div>

          {summaryError && (
            <Alert variant="destructive">
              <AlertTriangle />
              <AlertTitle>读取用户概览失败</AlertTitle>
              <AlertDescription>{summaryError}</AlertDescription>
            </Alert>
          )}

          {isEncrypted && (
            <Alert variant="destructive">
              <AlertTriangle />
              <AlertTitle>该用户数据尚未完成脱密迁移</AlertTitle>
              <AlertDescription>
                {summary?.error ||
                  "该用户仓库仍为旧版端到端加密格式。请让用户在最新版安伴客户端登录一次完成自动迁移后，再执行导出或导入。"}
              </AlertDescription>
            </Alert>
          )}

          {summaryLoading && !summary ? (
            <div className="grid gap-6 lg:grid-cols-3">
              {[0, 1, 2].map((i) => (
                <Skeleton key={i} className="h-72 rounded-xl" />
              ))}
            </div>
          ) : (
            <div className="grid gap-6 lg:grid-cols-3">
              {categoryConfigs.map(({ key, title, subtitle, includes, icon: Icon }) => {
                const st = catStates[key];
                const disabled = summaryLoading || isEncrypted;
                const med = summary?.medical;
                const hlth = summary?.health;
                const jrn = summary?.journey;

                const countText =
                  key === "medical"
                    ? `${med?.total ?? 0} 条记录 · ${med?.files ?? 0} 个附件`
                    : key === "health"
                      ? `${hlth?.total ?? 0} 条记录 · ${hlth?.files ?? 0} 个附件`
                      : `${jrn?.total ?? 0} 条记录 · ${jrn?.files ?? 0} 张图片`;

                const detailText =
                  key === "medical" && med
                    ? `文件夹 ${med.folders} · 档案 ${med.documents} · 看诊 ${med.visits} · 医嘱 ${med.instructions}`
                    : key === "health" && hlth
                      ? `指标记录 ${hlth.total} 条（含随手记与肿瘤标志物）`
                      : key === "journey" && jrn
                        ? `行程项目 ${jrn.journeys} 项 · 执行记录 ${jrn.entries} 条`
                        : "暂无统计";

                return (
                  <div
                    key={key}
                    className="flex flex-col justify-between gap-5 rounded-xl border bg-card p-6 shadow-xs"
                  >
                    <div className="flex flex-col gap-3">
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex items-center gap-2.5">
                          <div className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-secondary text-primary">
                            <Icon className="size-5" />
                          </div>
                          <div>
                            <h3 className="font-semibold">{title}</h3>
                            <p className="text-xs text-muted-foreground">
                              {subtitle}
                            </p>
                          </div>
                        </div>
                      </div>

                      <div className="rounded-lg bg-muted/60 px-3 py-2.5 text-xs">
                        <p className="font-medium text-foreground">{countText}</p>
                        <p className="mt-1 text-muted-foreground">{detailText}</p>
                      </div>

                      <p className="text-xs leading-5 text-muted-foreground">
                        {includes}
                      </p>
                    </div>

                    <div className="flex flex-col gap-4">
                      <Separator />

                      {/* 导出操作 */}
                      <div className="flex flex-col gap-2">
                        {st.exporting ? (
                          <div className="flex flex-col gap-2 rounded-lg border bg-muted/40 p-3">
                            <div className="flex items-center justify-between gap-2 text-xs">
                              <span className="font-medium text-foreground">
                                {st.exportEstimated > 0
                                  ? `正在传输：${formatBytes(st.exportLoaded)} / 约 ${formatBytes(st.exportEstimated)}`
                                  : "正在连接并流式打包…"}
                              </span>
                              <button
                                type="button"
                                onClick={() => cancelExport(key)}
                                className="inline-flex items-center gap-1 text-destructive hover:underline"
                              >
                                <X className="size-3.5" />
                                取消
                              </button>
                            </div>
                            <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
                              <div
                                className="h-full rounded-full bg-primary transition-all duration-200"
                                style={{
                                  width: `${
                                    st.exportEstimated > 0
                                      ? Math.min(
                                          99,
                                          Math.round(
                                            (st.exportLoaded /
                                              st.exportEstimated) *
                                              100,
                                          ),
                                        )
                                      : 15
                                  }%`,
                                }}
                              />
                            </div>
                            {st.exportRecords > 0 && (
                              <p className="text-[11px] text-muted-foreground">
                                共 {st.exportRecords} 条记录
                                {includeFiles
                                  ? ` · ${st.exportFiles} 个附件（流式下载中，无需等待全部打包）`
                                  : " · 仅清单表格"}
                              </p>
                            )}
                          </div>
                        ) : (
                          <Button
                            type="button"
                            variant="secondary"
                            className="w-full justify-center"
                            disabled={
                              disabled || dateInvalid || st.exporting || st.importing
                            }
                            onClick={() => handleExport(key)}
                          >
                            <Download data-icon="inline-start" />
                            {includeFiles
                              ? `导出${title} (.zip)`
                              : `极速导出${title}表格`}
                          </Button>
                        )}
                      </div>

                      {/* 导入操作 */}
                      <div className="flex flex-col gap-2.5 rounded-lg border border-dashed p-3.5">
                        <div className="flex items-center justify-between gap-2 text-xs">
                          <span className="font-medium text-foreground">
                            导入方式：
                          </span>
                          <div className="flex gap-1.5">
                            <button
                              type="button"
                              disabled={disabled || st.importing}
                              onClick={() =>
                                updateCatState(key, { mode: "merge" })
                              }
                              className={`rounded-md px-2 py-1 text-xs font-medium transition-colors ${
                                st.mode === "merge"
                                  ? "bg-primary text-primary-foreground"
                                  : "bg-muted text-muted-foreground hover:text-foreground"
                              }`}
                            >
                              合并追加
                            </button>
                            <button
                              type="button"
                              disabled={disabled || st.importing}
                              onClick={() =>
                                updateCatState(key, { mode: "replace" })
                              }
                              className={`rounded-md px-2 py-1 text-xs font-medium transition-colors ${
                                st.mode === "replace"
                                  ? "bg-destructive text-white"
                                  : "bg-muted text-muted-foreground hover:text-foreground"
                              }`}
                            >
                              覆盖该分类
                            </button>
                          </div>
                        </div>

                        <p className="text-[11px] leading-4 text-muted-foreground">
                          {st.mode === "merge"
                            ? "保留现有数据，按 ID 更新或追加导入记录。"
                            : "清空该用户原有的此分类数据后写入导入内容（不影响其他分类）。"}
                        </p>

                        <input
                          ref={(el) => {
                            fileInputRefs.current[key] = el;
                          }}
                          type="file"
                          accept=".zip,.json"
                          className="hidden"
                          onChange={(e) =>
                            handleImportFile(key, e.target.files?.[0])
                          }
                        />

                        <Button
                          type="button"
                          variant="outline"
                          className="w-full justify-center"
                          disabled={disabled || st.exporting || st.importing}
                          onClick={() => fileInputRefs.current[key]?.click()}
                        >
                          <Upload data-icon="inline-start" />
                          {st.importing
                            ? `正在导入 (${st.progress}%)…`
                            : `选择 .zip / .json 导入`}
                        </Button>
                      </div>

                      {st.error && (
                        <Alert variant="destructive">
                          <AlertTriangle />
                          <AlertTitle>操作失败</AlertTitle>
                          <AlertDescription>{st.error}</AlertDescription>
                        </Alert>
                      )}

                      {st.success && (
                        <Alert>
                          <CheckCircle2 className="text-primary" />
                          <AlertTitle>操作完成</AlertTitle>
                          <AlertDescription>{st.success}</AlertDescription>
                        </Alert>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          )}

          {/* 格式说明 */}
          <Alert>
            <FileArchive />
            <AlertTitle>统一导入导出包格式说明（ZIP / JSON）</AlertTitle>
            <AlertDescription>
              <p>
                导出的 <code>.zip</code> 压缩包内包含：
                <code>manifest.json</code>（标准结构化数据，支持跨用户无损恢复）、
                <code>records.csv</code>（UTF-8 BOM 表格汇总，可直接用 Excel 打开查看；含肿瘤标志物时另附 <code>tumor_markers.csv</code> 逐项明细表）以及{" "}
                <code>files/</code> 目录下的全部原始附件与图片。
              </p>
              <p>
                导入时会自动校验分类匹配度、字段合法性与文件夹/看诊/行程关联关系，并为所有附件在目标用户下重新生成独立的云端文件索引，确保多用户间数据完全隔离。
              </p>
            </AlertDescription>
          </Alert>
        </section>
      )}
    </div>
  );
}
