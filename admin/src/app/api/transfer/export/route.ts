import { cookies } from "next/headers";
import { sessionCookie } from "@/lib/api";

export const runtime = "nodejs";
export const maxDuration = 900;

const userIdPattern = /^[a-f0-9]{64}$/;
const validCategories = new Set(["medical", "health", "journey"]);
const datePattern = /^\d{4}-\d{2}-\d{2}$/;

export async function GET(request: Request) {
  const token = (await cookies()).get(sessionCookie)?.value;
  if (!token) {
    return Response.json({ error: "登录已过期，请重新登录" }, { status: 401 });
  }
  const { searchParams } = new URL(request.url);
  const userId = searchParams.get("userId") ?? "";
  const category = searchParams.get("category") ?? "";
  const startDate = searchParams.get("startDate") ?? "";
  const endDate = searchParams.get("endDate") ?? "";
  const includeFiles = searchParams.get("includeFiles") ?? "1";
  if (
    !userIdPattern.test(userId) ||
    !validCategories.has(category) ||
    (startDate && !datePattern.test(startDate)) ||
    (endDate && !datePattern.test(endDate))
  ) {
    return Response.json({ error: "无效的导出参数" }, { status: 400 });
  }

  try {
    const base = process.env.ANBAN_ADMIN_API_URL || "http://127.0.0.1:8024";
    const upstreamUrl = new URL(`/api/v1/admin/users/${userId}/export`, base);
    upstreamUrl.searchParams.set("category", category);
    if (startDate) upstreamUrl.searchParams.set("startDate", startDate);
    if (endDate) upstreamUrl.searchParams.set("endDate", endDate);
    upstreamUrl.searchParams.set("includeFiles", includeFiles === "0" ? "0" : "1");

    const upstream = await fetch(upstreamUrl, {
      headers: { Authorization: `Bearer ${token}` },
      cache: "no-store",
      signal: AbortSignal.any([request.signal, AbortSignal.timeout(900_000)]),
    });

    if (!upstream.ok) {
      return new Response(upstream.body, {
        status: upstream.status,
        headers: {
          "Content-Type":
            upstream.headers.get("Content-Type") ||
            "application/json; charset=utf-8",
          "Cache-Control": "no-store",
        },
      });
    }

    const headers = new Headers({
      "Content-Type":
        upstream.headers.get("Content-Type") || "application/zip",
      "Cache-Control": "no-store",
      "X-Accel-Buffering": "no",
    });
    for (const key of [
      "Content-Disposition",
      "X-Export-Estimated-Bytes",
      "X-Export-Total-Records",
      "X-Export-Total-Files",
    ]) {
      const value = upstream.headers.get(key);
      if (value) headers.set(key, value);
    }

    return new Response(upstream.body, {
      status: 200,
      headers,
    });
  } catch {
    return Response.json(
      { error: "导出失败，请检查网络连接后重试" },
      { status: 503 },
    );
  }
}
