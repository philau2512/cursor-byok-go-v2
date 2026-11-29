// Module thuần tách riêng khỏi appState.js để chạy được bằng `node --test`: appState.js import
// qua alias "@/..." nên chỉ Vite nạp được, còn Node thì chết ngay ở dòng import.
//
// Backend (internal/bridge/metrics.go HomeMetricsSummary + internal/backend/forwarder
// /usage_store.go) gửi bốn bộ đếm KHÁC NHAU:
//   providerCallsTotal  số lần gọi nhà cung cấp (một turn có thể vài lần vì tool loop)
//   turnsTotal          số turn trong lịch sử
//   validTurnsTotal     turn kết thúc done
//   invalidTurnsTotal   turn kết thúc lỗi/hủy
// Mỗi turn event tăng đúng một trong hai bộ đếm valid/invalid, nên
// validTurnsTotal + invalidTurnsTotal == turnsTotal. Gộp các bộ đếm này thành một số là UI
// luôn báo "100% hợp lệ" và mất hẳn khả năng nhìn thấy turn lỗi.

function asString(value) {
  if (typeof value === "string") {
    return value.trim();
  }
  if (value instanceof String) {
    return value.toString().trim();
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return String(value);
  }
  return "";
}

function asPositiveInteger(value) {
  const text = asString(value);
  if (!text || !/^\d+$/.test(text)) {
    return 0;
  }
  const parsed = Number(text);
  return parsed > 0 ? parsed : 0;
}

function asNullableRate(value) {
  if (typeof value === "number" && Number.isFinite(value)) {
    return value;
  }
  return null;
}

export function normalizeHomeMetrics(source) {
  const raw = source && typeof source === "object" ? source : {};
  const turnsTotal = asPositiveInteger(raw.turnsTotal);
  return {
    // payload cũ trước đổi tên chưa có providerCallsTotal thì turnsTotal là gần đúng nhất.
    providerCallsTotal: asPositiveInteger(raw.providerCallsTotal ?? raw.turnsTotal),
    turnsTotal,
    validTurnsTotal: asPositiveInteger(raw.validTurnsTotal),
    invalidTurnsTotal: asPositiveInteger(raw.invalidTurnsTotal),
    requestTokensTotal: asPositiveInteger(raw.requestTokensTotal),
    promptTokensTotal: asPositiveInteger(raw.promptTokensTotal),
    cacheReadTokens: asPositiveInteger(raw.cacheReadTokens),
    cacheWriteTokens: asPositiveInteger(raw.cacheWriteTokens),
    cacheHitRate: asNullableRate(raw.cacheHitRate),
  };
}

// turnOutcomeKnown trả true khi payload thật sự có số liệu hợp lệ/bất thường của turn.
// Trường hợp false nhưng turnsTotal > 0 là payload đời cũ chưa tách valid/invalid: UI phải ẩn
// tỉ lệ thay vì báo 0% hợp lệ, vì đó là "chưa biết" chứ không phải "toàn bộ turn hỏng".
export function turnOutcomeKnown(metrics) {
  if (!metrics || typeof metrics !== "object") {
    return false;
  }
  if (asPositiveInteger(metrics.turnsTotal) <= 0) {
    return false;
  }
  return (
    asPositiveInteger(metrics.validTurnsTotal) + asPositiveInteger(metrics.invalidTurnsTotal) > 0
  );
}
