import { cookies } from "next/headers";
import { sessionCookie } from "@/lib/api";

export const runtime = "nodejs";
export const maxDuration = 600;

const userIdPattern = /^[a-f0-9]{64}$/;
const validCategories = new Set(["medical", "health", "journey"]);

export async function GET(request: Request) {
  const token = (await cookies()).get(sessionCookie)?.value;
  if (!token) {
    return Response.json({ error: "登录已过期，请重新登录" }, { status: 401 });
  }
  const { searchParams } = new URL(request.url);
  const userId = searchParams.get("userId") ?? "";
  const category = searchParams.get("category") ?? "";
  if (!userIdPattern.test(userId) || !validCategories.has(category)) {
    return Response.json({ error: "无效的导出参数" }, { status: 400 });
  }

  try {
    const base = process.env.ANBAN_ADMIN_API_URL || "http://127.0.0.1:8024";
    const upstream = await fetch(
      new URL(
        `/api/v1/admin/users/${userId}/export?category=${category}`,
        base,
      ),
      {
        headers: { Authorization: `Bearer ${token}` },
        cache: "no-store",
        signal: AbortSignal.any([request.signal, AbortSignal.timeout(600_000)]),
      },
    );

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
    });
    const disposition = upstream.headers.get("Content-Disposition");
    if (disposition) {
      headers.set("Content-Disposition", disposition);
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
