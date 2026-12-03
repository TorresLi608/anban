import { cookies } from "next/headers";
import { sessionCookie } from "@/lib/api";

export const runtime = "nodejs";

const userIdPattern = /^[a-f0-9]{64}$/;
const datePattern = /^\d{4}-\d{2}-\d{2}$/;

export async function GET(request: Request) {
  const token = (await cookies()).get(sessionCookie)?.value;
  if (!token) {
    return Response.json({ error: "登录已过期，请重新登录" }, { status: 401 });
  }
  const { searchParams } = new URL(request.url);
  const userId = searchParams.get("userId") ?? "";
  const startDate = searchParams.get("startDate") ?? "";
  const endDate = searchParams.get("endDate") ?? "";
  if (
    !userIdPattern.test(userId) ||
    (startDate && !datePattern.test(startDate)) ||
    (endDate && !datePattern.test(endDate))
  ) {
    return Response.json({ error: "无效的查询参数" }, { status: 400 });
  }

  try {
    const base = process.env.ANBAN_ADMIN_API_URL || "http://127.0.0.1:8024";
    const upstreamUrl = new URL(`/api/v1/admin/users/${userId}/summary`, base);
    if (startDate) upstreamUrl.searchParams.set("startDate", startDate);
    if (endDate) upstreamUrl.searchParams.set("endDate", endDate);
    const upstream = await fetch(upstreamUrl, {
      headers: { Authorization: `Bearer ${token}` },
      cache: "no-store",
      signal: AbortSignal.any([request.signal, AbortSignal.timeout(30_000)]),
    });
    return new Response(upstream.body, {
      status: upstream.status,
      headers: {
        "Content-Type": "application/json; charset=utf-8",
        "Cache-Control": "no-store",
      },
    });
  } catch {
    return Response.json(
      { error: "读取用户数据概览失败，请稍后重试" },
      { status: 503 },
    );
  }
}
