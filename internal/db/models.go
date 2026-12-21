package db

import "time"

// User 对应存量 user 表。
type User struct {
	ID                   int64          `json:"id"`
	Name                 string         `json:"name"`
	Email                string         `json:"email,omitempty"`
	HashedPassword       string         `json:"-"` // 严禁输出到任何 JSON 响应
	IsActive             bool           `json:"is_active"`
	IsSuperuser          bool           `json:"is_superuser"`
	Avatar               string         `json:"avatar,omitempty"`
	IsOTP                bool           `json:"is_otp"`
	OTPSecret            string         `json:"-"` // 严禁输出到任何 JSON 响应
	Settings             map[string]any `json:"settings"`
	NotificationIdentity string         `json:"notification_identity,omitempty"`
}

// PassKey 对应存量 passkey 表。
type PassKey struct {
	ID           int64      `json:"id"`
	UserID       int64      `json:"user_id"`
	CredentialID string     `json:"credential_id"`
	PublicKey    string     `json:"-"`
	SignCount    int        `json:"sign_count"`
	Name         string     `json:"name"`
	AAGUID       string     `json:"aaguid,omitempty"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	IsActive     bool       `json:"is_active"`
	Transports   string     `json:"transports,omitempty"`
}

// McpApiKey 对应存量 mcpapikey 表（仅存 SHA-256 摘要，绝不存明文）。
type McpApiKey struct {
	ID            int64      `json:"id"`
	UserID        int64      `json:"user_id"`
	OwnerIdentity string     `json:"owner_identity"`
	KeyID         string     `json:"key_id"`
	KeyHash       string     `json:"-"`
	KeyPrefix     string     `json:"key_prefix"`
	Name          string     `json:"name"`
	Scopes        []string   `json:"scopes"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
}

// SchedulerHistoryRecord 对应存量 schedulerhistory 表。
type SchedulerHistoryRecord struct {
	ID         int64  `json:"id"`
	JobID      string `json:"job_id"`
	Name       string `json:"name,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Status     string `json:"status"`
	Success    bool   `json:"success"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at"`
	Error      string `json:"error,omitempty"`
}

// MonthlyTransferStats 对应仪表盘月度整理统计。
type MonthlyTransferStats struct {
	MovieCount   int `json:"movie_count_month"`
	TVCount      int `json:"tv_count_month"`
	EpisodeCount int `json:"episode_count_month"`
}
