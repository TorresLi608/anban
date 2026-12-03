import { adminApi, requireAdmin } from "@/lib/api";
import type { AdminUser } from "@/lib/types";
import { DataTransferPanel } from "@/components/data-transfer-panel";

export const metadata = { title: "导出导入管理" };

export default async function DataTransferPage() {
  await requireAdmin();
  const { users } = await adminApi<{ users: AdminUser[] }>("users");

  return (
    <>
      <header className="mb-9 flex flex-col gap-3">
        <p className="text-xs tracking-[.2em] text-muted-foreground">
          数据迁移 / DATA TRANSFER
        </p>
        <h1 className="text-3xl font-semibold tracking-tight">导出导入管理</h1>
        <p className="text-sm leading-6 text-muted-foreground">
          选择目标用户，按分类导出或导入医疗资料、健康记录与化疗维护行程。导出包内含结构化清单（manifest.json）、可读表格（records.csv）及原始附件文件（files/）。
        </p>
      </header>
      <DataTransferPanel initialUsers={users} />
    </>
  );
}
