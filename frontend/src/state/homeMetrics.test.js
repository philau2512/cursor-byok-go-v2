import assert from "node:assert/strict";
import test from "node:test";

import { normalizeHomeMetrics, turnOutcomeKnown } from "./homeMetrics.js";

// Backend gửi bốn bộ đếm độc lập (internal/bridge/metrics.go). Trước bản sửa,
// normalizeHomeMetrics gộp cả ba bộ đếm turn về providerCallsTotal nên thẻ "有效占比" luôn là
// 100% và số turn lỗi không bao giờ xuất hiện.
test("giữ nguyên bốn bộ đếm riêng biệt từ payload thật", () => {
  const metrics = normalizeHomeMetrics({
    providerCallsTotal: 25,
    turnsTotal: 10,
    validTurnsTotal: 6,
    invalidTurnsTotal: 4,
    requestTokensTotal: 900000,
    promptTokensTotal: 800000,
    cacheReadTokens: 600000,
    cacheWriteTokens: 30000,
    cacheHitRate: 0.62,
  });

  assert.equal(metrics.providerCallsTotal, 25, "provider call không được nhân làm số turn");
  assert.equal(metrics.turnsTotal, 10);
  assert.equal(metrics.validTurnsTotal, 6);
  assert.equal(metrics.invalidTurnsTotal, 4, "turn lỗi không được phép thành 0");
  assert.equal(metrics.requestTokensTotal, 900000);
  assert.equal(metrics.promptTokensTotal, 800000);
  assert.equal(metrics.cacheReadTokens, 600000);
  assert.equal(metrics.cacheWriteTokens, 30000);
  assert.equal(metrics.cacheHitRate, 0.62);

  // bất biến phía usage_store.go: mỗi turn event tăng đúng một trong hai bộ đếm
  assert.equal(
    metrics.validTurnsTotal + metrics.invalidTurnsTotal,
    metrics.turnsTotal,
    "valid + invalid phải khớp turnsTotal",
  );
  assert.equal(metrics.validTurnsTotal / metrics.turnsTotal, 0.6, "tỉ lệ hợp lệ phải là 60%");
});

test("payload đời cũ chỉ có turnsTotal: không bịa số hợp lệ", () => {
  const metrics = normalizeHomeMetrics({ turnsTotal: 7, requestTokensTotal: 100 });
  assert.equal(metrics.turnsTotal, 7);
  assert.equal(metrics.providerCallsTotal, 7, "fallback tương thích ngược vẫn giữ");
  assert.equal(metrics.validTurnsTotal, 0);
  assert.equal(metrics.invalidTurnsTotal, 0);
  // có turn nhưng chưa có bằng chứng hợp lệ/không hợp lệ -> UI ẩn tỉ lệ, không báo 0%
  assert.equal(turnOutcomeKnown(metrics), false);
});

test("input rác không sinh NaN", () => {
  for (const source of [undefined, null, 42, "x", {}, { turnsTotal: -5 }, { turnsTotal: 2.5 }, { turnsTotal: "12" }]) {
    const metrics = normalizeHomeMetrics(source);
    for (const key of [
      "providerCallsTotal",
      "turnsTotal",
      "validTurnsTotal",
      "invalidTurnsTotal",
      "requestTokensTotal",
      "promptTokensTotal",
      "cacheReadTokens",
      "cacheWriteTokens",
    ]) {
      assert.ok(Number.isInteger(metrics[key]), `${key} phải là số nguyên: ${metrics[key]}`);
      assert.ok(metrics[key] >= 0, `${key} không được âm: ${metrics[key]}`);
    }
    assert.ok(metrics.cacheHitRate === null || Number.isFinite(metrics.cacheHitRate));
  }
  // chuỗi chữ số là dạng Wails/JSON hay trả, phải nhận đúng
  assert.equal(normalizeHomeMetrics({ turnsTotal: "12" }).turnsTotal, 12);
  // số âm và số thập phân là dữ liệu hỏng -> 0 chứ không phải -5 hay 2.5
  assert.equal(normalizeHomeMetrics({ turnsTotal: -5 }).turnsTotal, 0);
  assert.equal(normalizeHomeMetrics({ turnsTotal: 2.5 }).turnsTotal, 0);
});

test("turnOutcomeKnown phân biệt không có turn với thiếu số liệu", () => {
  assert.equal(turnOutcomeKnown(normalizeHomeMetrics({
    turnsTotal: 10,
    validTurnsTotal: 6,
    invalidTurnsTotal: 4,
  })), true);
  // không turn nào: tỉ lệ vô nghĩa, card đã tự ẩn khi turnsTotal <= 0
  assert.equal(turnOutcomeKnown(normalizeHomeMetrics({})), false);
  assert.equal(turnOutcomeKnown(null), false);
  assert.equal(turnOutcomeKnown({ turnsTotal: 3, validTurnsTotal: 3, invalidTurnsTotal: 0 }), true);
});
