package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxWorkflowWorkers 单个工作流允许配置的最大并发 worker 数上限。
	MaxWorkflowWorkers = 64
	// MaxActionTimeoutSeconds 单个动作允许配置的最大超时秒数（24 小时，远低于 time.Duration 溢出阈值）。
	MaxActionTimeoutSeconds = 86400
	// MaxLoopIntervalSeconds 单个动作循环间隔允许配置的最大秒数（24 小时）。
	MaxLoopIntervalSeconds = 86400
	// MaxRetryAttempts 单个动作允许配置的最大重试次数上限。
	MaxRetryAttempts = 100
	// MaxRetryIntervalSeconds 单个动作重试基础间隔允许配置的最大秒数（1 小时）。
	MaxRetryIntervalSeconds = 3600.0
	// MaxRetryBackoff 单个动作重试指数退避倍率上限。
	MaxRetryBackoff = 100.0
)

// ValidateWorkflowState 校验并规范化工作流状态枚举。
// 创建工作流时仅允许空值（默认 W）、W（等待）或 P（暂停）。
func ValidateWorkflowState(raw string, allowEmpty bool) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		if allowEmpty {
			return "W", nil
		}
		return "", errors.New("工作流状态不能为空，仅支持 W 或 P")
	}
	switch s {
	case "W", "P":
		return s, nil
	default:
		return "", fmt.Errorf("无效的工作流状态 %q，仅支持 W（等待）或 P（暂停）", raw)
	}
}

// ValidateWorkflowDefinition 对工作流 DAG 结构与全部执行参数做统一权威校验。
// 拒绝：空节点 ID、重复节点 ID、悬空边、自循环、有向环路、负数或超上限的 timeout/loop_interval/retry/max_workers。
func ValidateWorkflowDefinition(wf *Workflow) error {
	if wf == nil {
		return errors.New("工作流定义不能为空")
	}
	if wf.ExecutionConfig != nil {
		if wf.ExecutionConfig.MaxWorkers < 0 {
			return fmt.Errorf("工作流 execution_config.max_workers 不能为负数: %d", wf.ExecutionConfig.MaxWorkers)
		}
		if wf.ExecutionConfig.MaxWorkers > MaxWorkflowWorkers {
			return fmt.Errorf("工作流 execution_config.max_workers 超出上限（最大 %d）: %d", MaxWorkflowWorkers, wf.ExecutionConfig.MaxWorkers)
		}
	}

	actions := make(map[string]Action, len(wf.Actions))
	order := make([]string, 0, len(wf.Actions))
	for i, a := range wf.Actions {
		if errs := validateActionExecutionParams(a); len(errs) > 0 {
			return errors.New(errs[0])
		}
		id := strings.TrimSpace(a.ID)
		if id == "" {
			// HUNT2-10：无论是否存在连线，均强制要求每条 Action.ID 非空，避免校验放行却被执行器静默跳过返回假成功
			return fmt.Errorf("第 %d 个工作流节点缺少有效的 id", i+1)
		}
		if _, dup := actions[id]; dup {
			return fmt.Errorf("工作流存在重复的节点 id: %s", id)
		}
		actions[id] = a
		order = append(order, id)
	}

	for i, f := range wf.Flows {
		src := strings.TrimSpace(f.Source)
		dst := strings.TrimSpace(f.Target)
		if src == "" || dst == "" {
			return fmt.Errorf("第 %d 条工作流连线缺少 source 或 target", i+1)
		}
		if _, ok := actions[src]; !ok {
			return fmt.Errorf("工作流连线引用了不存在的源节点: %s", src)
		}
		if _, ok := actions[dst]; !ok {
			return fmt.Errorf("工作流连线引用了不存在的目标节点: %s", dst)
		}
		if src == dst {
			return fmt.Errorf("工作流节点不允许自循环: %s", src)
		}
	}

	if cycle := DetectCycleNodes(actions, order, wf.Flows); len(cycle) > 0 {
		return fmt.Errorf("%w：%s", ErrWorkflowCycleDetected, strings.Join(cycle, "、"))
	}
	return nil
}

// validateActionExecutionParams 校验单个动作的 timeout / loop_interval / retry 参数边界（兼容顶层与 data 嵌套配置）。
func validateActionExecutionParams(a Action) []string {
	label := strings.TrimSpace(a.Name)
	if label == "" {
		label = strings.TrimSpace(a.ID)
	}
	if label == "" {
		label = a.Type
	}
	var errs []string

	if a.Timeout < 0 {
		errs = append(errs, fmt.Sprintf("节点[%s] timeout 不能为负数: %d", label, a.Timeout))
	} else if a.Timeout > MaxActionTimeoutSeconds {
		errs = append(errs, fmt.Sprintf("节点[%s] timeout 超出安全上限（最大 %d 秒）: %d", label, MaxActionTimeoutSeconds, a.Timeout))
	}
	if a.LoopInterval < 0 {
		errs = append(errs, fmt.Sprintf("节点[%s] loop_interval 不能为负数: %d", label, a.LoopInterval))
	} else if a.LoopInterval > MaxLoopIntervalSeconds {
		errs = append(errs, fmt.Sprintf("节点[%s] loop_interval 超出安全上限（最大 %d 秒）: %d", label, MaxLoopIntervalSeconds, a.LoopInterval))
	}
	if a.Retry != nil {
		errs = append(errs, validateRetryConfig(label, *a.Retry)...)
	}

	if a.Data != nil {
		if raw, exists := a.Data["timeout"]; exists && raw != nil && raw != "" {
			n, ok := parseStrictInt64(raw)
			if !ok {
				errs = append(errs, fmt.Sprintf("节点[%s] data.timeout 必须为整数", label))
			} else if n < 0 {
				errs = append(errs, fmt.Sprintf("节点[%s] data.timeout 不能为负数: %d", label, n))
			} else if n > MaxActionTimeoutSeconds {
				errs = append(errs, fmt.Sprintf("节点[%s] data.timeout 超出安全上限（最大 %d 秒）: %d", label, MaxActionTimeoutSeconds, n))
			}
		}
		if raw, exists := a.Data["loop_interval"]; exists && raw != nil && raw != "" {
			n, ok := parseStrictInt64(raw)
			if !ok {
				errs = append(errs, fmt.Sprintf("节点[%s] data.loop_interval 必须为整数", label))
			} else if n < 0 {
				errs = append(errs, fmt.Sprintf("节点[%s] data.loop_interval 不能为负数: %d", label, n))
			} else if n > MaxLoopIntervalSeconds {
				errs = append(errs, fmt.Sprintf("节点[%s] data.loop_interval 超出安全上限（最大 %d 秒）: %d", label, MaxLoopIntervalSeconds, n))
			}
		}
		if raw, exists := a.Data["retry"]; exists && raw != nil {
			errs = append(errs, validateRawRetryValue(label, raw)...)
		}
	}
	return errs
}

func validateRawRetryValue(label string, raw any) []string {
	switch v := raw.(type) {
	case []any:
		if len(v) == 0 {
			return nil
		}
		return []string{fmt.Sprintf("节点[%s] retry 配置格式无效", label)}
	case map[string]any:
		var errs []string
		if ma, ok := v["max_attempts"]; ok && ma != nil && ma != "" {
			n, valid := parseStrictInt64(ma)
			if !valid {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.max_attempts 必须为整数", label))
			} else if n < 0 {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.max_attempts 不能为负数: %d", label, n))
			} else if n > MaxRetryAttempts {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.max_attempts 超出上限（最大 %d）: %d", label, MaxRetryAttempts, n))
			}
		}
		if iv, ok := v["interval"]; ok && iv != nil && iv != "" {
			f, valid := parseStrictFloat64(iv)
			if !valid || math.IsNaN(f) || math.IsInf(f, 0) {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 必须为有限数字", label))
			} else if f < 0 {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 不能为负数: %v", label, f))
			} else if f > MaxRetryIntervalSeconds {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 超出安全上限（最大 %.0f 秒）: %v", label, MaxRetryIntervalSeconds, f))
			}
		}
		if bf, ok := v["backoff"]; ok && bf != nil && bf != "" {
			f, valid := parseStrictFloat64(bf)
			if !valid || math.IsNaN(f) || math.IsInf(f, 0) {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 必须为有限数字", label))
			} else if f < 0 {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 不能为负数: %v", label, f))
			} else if f > MaxRetryBackoff {
				errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 超出上限（最大 %.0f）: %v", label, MaxRetryBackoff, f))
			}
		}
		return errs
	default:
		n, ok := parseStrictInt64(raw)
		if !ok {
			if s, isStr := raw.(string); isStr && strings.TrimSpace(s) == "" {
				return nil
			}
			return []string{fmt.Sprintf("节点[%s] retry 配置格式无效", label)}
		}
		if n < 0 {
			return []string{fmt.Sprintf("节点[%s] retry 不能为负数: %d", label, n)}
		}
		if n > MaxRetryAttempts {
			return []string{fmt.Sprintf("节点[%s] retry 超出上限（最大 %d）: %d", label, MaxRetryAttempts, n)}
		}
		return nil
	}
}

func validateRetryConfig(label string, rc RetryConfig) []string {
	var errs []string
	if rc.MaxAttempts < 0 {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.max_attempts 不能为负数: %d", label, rc.MaxAttempts))
	} else if rc.MaxAttempts > MaxRetryAttempts {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.max_attempts 超出上限（最大 %d）: %d", label, MaxRetryAttempts, rc.MaxAttempts))
	}
	if math.IsNaN(rc.Interval) || math.IsInf(rc.Interval, 0) {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 必须为有限数字", label))
	} else if rc.Interval < 0 {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 不能为负数: %v", label, rc.Interval))
	} else if rc.Interval > MaxRetryIntervalSeconds {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.interval 超出安全上限（最大 %.0f 秒）: %v", label, MaxRetryIntervalSeconds, rc.Interval))
	}
	if math.IsNaN(rc.Backoff) || math.IsInf(rc.Backoff, 0) {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 必须为有限数字", label))
	} else if rc.Backoff < 0 {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 不能为负数: %v", label, rc.Backoff))
	} else if rc.Backoff > MaxRetryBackoff {
		errs = append(errs, fmt.Sprintf("节点[%s] retry.backoff 超出上限（最大 %.0f）: %v", label, MaxRetryBackoff, rc.Backoff))
	}
	return errs
}

func parseStrictInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, false
		}
		if v > float64(math.MaxInt64) || v < float64(math.MinInt64) {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
		if f, err := v.Float64(); err == nil {
			return parseStrictInt64(f)
		}
		return 0, false
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func parseStrictFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// safeSecondsToDuration 将正整秒数安全转换为 time.Duration，避免 int64 乘法溢出成负数。
func safeSecondsToDuration(sec int, maxSec int) time.Duration {
	if sec <= 0 {
		return 0
	}
	if maxSec <= 0 || maxSec > MaxActionTimeoutSeconds {
		maxSec = MaxActionTimeoutSeconds
	}
	if sec > maxSec {
		sec = maxSec
	}
	return time.Duration(sec) * time.Second
}

// safeFloatSecondsToDuration 将正浮点秒数安全转换为 time.Duration，彻底防御 NaN/Inf/float64 转换溢出成负值。
func safeFloatSecondsToDuration(sec float64, maxSec float64) time.Duration {
	if math.IsNaN(sec) || sec <= 0 {
		return 0
	}
	if maxSec <= 0 || maxSec > MaxRetryIntervalSeconds {
		maxSec = MaxRetryIntervalSeconds
	}
	if math.IsInf(sec, 1) || sec > maxSec {
		return time.Duration(maxSec * float64(time.Second))
	}
	d := time.Duration(sec * float64(time.Second))
	if d < 0 {
		return time.Duration(maxSec * float64(time.Second))
	}
	return d
}
