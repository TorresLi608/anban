export type AndroidRelease = {
  versionCode: number;
  versionName: string;
  downloadUrl: string;
  releaseNotes: string;
};
export type ReleaseState = {
  revision: number;
  enabled: boolean;
  release: AndroidRelease | null;
  updatedAt: string;
};
export const healthFields = [
  {
    key: "stoolStatus",
    label: "大便情况",
    description: "记录大便时可选择的情况。",
  },
  {
    key: "urineStatus",
    label: "小便情况",
    description: "记录小便时可选择的情况。",
  },
  {
    key: "urineColor",
    label: "小便颜色",
    description: "帮助使用者描述小便颜色。",
  },
  {
    key: "urineAppearance",
    label: "小便性状",
    description: "帮助使用者描述清澈度与泡沫。",
  },
] as const;
export type HealthKey = (typeof healthFields)[number]["key"];
export type HealthState = {
  revision: string;
  options: Record<HealthKey, string[]>;
};
export type ActionResult<T = never> = {
  error?: string;
  data?: T;
  success?: string;
};

export type TransferCategory = "medical" | "health" | "journey";
export type ImportMode = "merge" | "replace";

export type AdminUser = {
  id: string;
  username: string;
  createdAt: string;
  revision: number;
  updatedAt: string | null;
  vaultStatus: "empty" | "plain" | "chunked" | "encrypted";
  profileName?: string;
};

export type UserTransferSummary = {
  user: {
    id: string;
    username: string;
  };
  revision: number;
  updatedAt: string | null;
  vaultStatus: "empty" | "plain" | "chunked" | "encrypted";
  profileName?: string;
  error?: string;
  medical?: {
    total: number;
    folders: number;
    documents: number;
    visits: number;
    instructions: number;
    files: number;
  };
  health?: {
    total: number;
    byKind: Record<string, number>;
    files: number;
  };
  journey?: {
    total: number;
    journeys: number;
    entries: number;
    files: number;
  };
};

export type TransferImportResult = {
  ok: boolean;
  user: {
    id: string;
    username: string;
  };
  category: TransferCategory;
  mode: ImportMode;
  importedRecords: number;
  totalCategoryRecords: number;
  importedFiles: number;
  revision: number;
  updatedAt: string;
};
