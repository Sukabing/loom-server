package main

import "log/slog"

// auditLog 记录一次管理动作。
//
// 只写三样东西：动作、目标 UID、结果；时间由日志框架自动带。
// 密钥、token、请求体一律不进来 —— 审计日志自己不能变成凭据泄漏源，
// 否则它就从"追责依据"变成了"第二份密钥副本"。
//
// 字段固定成 action / target / result，方便以后按字段检索，
// 也方便测试断言"日志里只出现这三样"。
func auditLog(action, target, result string) {
	slog.Info("admin audit", "action", action, "target", target, "result", result)
}
