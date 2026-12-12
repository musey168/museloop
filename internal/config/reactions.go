package config

import "strings"

// ReactionSetting 是一类反应的节奏配置（reactions.<类别>，#124 / F28）。
// 毫秒整数口径与 hooks.timeout_ms、Sortie reactions.*.poll_interval_ms 一致（Apache-2.0 §4）。
// 零值表示该键未配置：由 reaction.Policy.normalized 补运行时默认，两层各写一部分互不抹掉。
type ReactionSetting struct {
	IntervalMS   int // 检查周期（毫秒），>0
	CooldownMS   int // 触发后冷却窗口（毫秒）：-1 未配置（取默认），显式 0 表示关冷却
	MaxAttempts  int // 最多触发几次续跑，>0；不写用默认
	BackoffMaxMS int // 连续探测失败退避封顶（毫秒），>=0
}

// ReactionCooldownUnset 是 cooldown_ms 未配置时的取值：与「显式 0＝关冷却」区分开
// （口径同 gate.retry_limit 的 GateRetryUnset）。
const ReactionCooldownUnset = -1

// reactionKinds 是 reactions 段认的七类（与 internal/reaction.Kinds 取值一致；
// config 不反向依赖 reaction，类别合法性在 reaction.Reload 再校一次）。
var reactionKinds = []string{"label_commands", "ci_failure", "review_comments", "bot_review",
	"merge_conflicts", "auto_merge", "merge_completion"}

// reactionSettingKeys 是每类下认的节奏键，报错时列全。
var reactionSettingKeys = []string{"interval_ms", "cooldown_ms", "max_attempts", "backoff_max_ms"}

// parseReactionsInto 解析 reactions 段并按「类别 → 键」逐键覆盖进 dst（#124）。
// 与 gate/budget 同口径：本层没写的键沿用上一层的值；未知类别与坏值点名到具体键（ADR 0007）。
func parseReactionsInto(val any, dst map[string]ReactionSetting) error {
	m, err := asMap("reactions", val)
	if err != nil {
		return err
	}
	for kind, raw := range m {
		if !validReactionKind(kind) {
			return &ConfigError{Key: "reactions." + kind,
				Expect: "无法识别的反应类别；支持：" + strings.Join(reactionKinds, "、")}
		}
		fields, err := asMap("reactions."+kind, raw)
		if err != nil {
			return err
		}
		setting, seen := dst[kind]
		if !seen {
			setting = ReactionSetting{CooldownMS: ReactionCooldownUnset}
		}
		for key, v := range fields {
			path := "reactions." + kind + "." + key
			switch key {
			case "interval_ms":
				n, ok := v.(int)
				if !ok || n < 1 {
					return &ConfigError{Key: path, Expect: "不小于 1 的整数毫秒（检查周期），例如 60000；不写这个键才用默认值"}
				}
				setting.IntervalMS = n
			case "cooldown_ms":
				n, ok := v.(int)
				if !ok || n < 0 {
					return &ConfigError{Key: path, Expect: "不小于 0 的整数毫秒（触发后冷却窗口；0 表示关冷却），例如 300000"}
				}
				setting.CooldownMS = n
			case "max_attempts":
				n, ok := v.(int)
				if !ok || n < 1 {
					return &ConfigError{Key: path, Expect: "不小于 1 的整数（最多触发几次续跑），例如 3；不写这个键才用默认值"}
				}
				setting.MaxAttempts = n
			case "backoff_max_ms":
				n, ok := v.(int)
				if !ok || n < 0 {
					return &ConfigError{Key: path, Expect: "不小于 0 的整数毫秒（连续探测失败退避封顶），例如 300000"}
				}
				setting.BackoffMaxMS = n
			default:
				return &ConfigError{Key: path,
					Expect: "无法识别的键；reactions." + kind + " 下支持：" + strings.Join(reactionSettingKeys, "、")}
			}
		}
		dst[kind] = setting
	}
	return nil
}

func validReactionKind(kind string) bool {
	for _, known := range reactionKinds {
		if kind == known {
			return true
		}
	}
	return false
}
