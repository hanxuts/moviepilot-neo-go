package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const cloud139CredsConfigKey = "Cloud139Credentials"

// cloud139StoragesMu 串行化对 systemconfig["Storages"] 中 u139 凭据的读改写，避免并发续期与保存配置互相覆盖。
var cloud139StoragesMu sync.Mutex

// NormalizeCloudStorageSlug 将云盘别名统一规范化为标准存储标识（u115 / u139 / 其他保持小写）。
func NormalizeCloudStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "115", "u115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	default:
		return s
	}
}

// IsSupportedCloudStorage 判断存储标识是否属于已接入的直链/整理云盘。
func IsSupportedCloudStorage(raw string) bool {
	s := NormalizeCloudStorageSlug(raw)
	return s == "u115" || s == "u139"
}

// LoadCloud139CredentialsFromDB 从 Cloud139Credentials 与 Storages(type=="u139")
// 合并加载移动云盘凭据并原子热注入运行期 cloud139.Client。
func LoadCloud139CredentialsFromDB(ctx context.Context, database *db.DB, cli *cloud139.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var stored cloud139.Credential
	if raw, ok, err := database.GetConfig(ctx, cloud139CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.Authorization) {
		stored.Authorization = ""
	}
	stored.Mode = cloud139.NormalizeMode(string(stored.Mode))

	// 从 Storages 中合并用户手动填写的 u139 配置
	if rawStorages, ok, err := database.GetConfig(ctx, "Storages"); err == nil && ok && rawStorages != nil {
		if b, err := json.Marshal(rawStorages); err == nil {
			var list []map[string]any
			if json.Unmarshal(b, &list) == nil {
				for _, item := range list {
					if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
						continue
					}
					cfgMap, _ := item["config"].(map[string]any)
					if cfgMap == nil {
						continue
					}
					if auth := firstNonEmptyCloudStr(
						cloudStrVal(cfgMap["authorization"]),
						cloudStrVal(cfgMap["auth"]),
						cloudStrVal(cfgMap["token"]),
					); !isMaskedCloudSecret(auth) {
						normAuth := cloud139.NormalizeAuthorization(auth)
						if normAuth != stored.Authorization {
							// 换了新凭据时清空旧路由缓存，强制按新账号探测
							stored.APIHost = ""
						}
						stored.Authorization = normAuth
					}
					if modeStr := cloudStrVal(cfgMap["mode"]); modeStr != "" {
						normMode := cloud139.NormalizeMode(modeStr)
						if normMode != stored.Mode {
							stored.APIHost = ""
						}
						stored.Mode = normMode
					}
					if rootID := cloudStrVal(cfgMap["root_id"]); rootID != "" {
						stored.RootID = rootID
					}
					if apiHost := cloudStrVal(cfgMap["api_host"]); apiHost != "" && stored.APIHost == "" {
						stored.APIHost = apiHost
					}
				}
			}
		}
	}

	cli.SyncCredential(stored)
}

// PersistCloud139CredentialToDB 将续期或探测路由后的移动云盘凭据持久化至 Cloud139Credentials 与 Storages。
func PersistCloud139CredentialToDB(database *db.DB, cred cloud139.Credential) {
	if database == nil || isMaskedCloudSecret(cred.Authorization) {
		return
	}
	ctx := context.Background()
	cred.Authorization = cloud139.NormalizeAuthorization(cred.Authorization)
	cred.Mode = cloud139.NormalizeMode(string(cred.Mode))
	_ = database.SetConfig(ctx, cloud139CredsConfigKey, cred)
	syncCloud139ToStorages(ctx, database, cred)
}

// DeleteCloud139CredentialsFromDB 显式清除数据库中的移动云盘凭据，同步清理 Cloud139Credentials 与
// Storages(u139) 中的 authorization/auth/token/api_host，保留存储实例与 mode/root_id 配置。
func DeleteCloud139CredentialsFromDB(ctx context.Context, database *db.DB) error {
	if database == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()

	if err := database.SetConfig(ctx, cloud139CredsConfigKey, cloud139.Credential{}); err != nil {
		return err
	}
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil {
		return err
	}
	if !ok || rawStorages == nil {
		return nil
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return err
	}
	var list []map[string]any
	if err := json.Unmarshal(b, &list); err != nil || len(list) == 0 {
		return nil
	}
	updated := false
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		for _, field := range []string{"authorization", "auth", "token", "api_host"} {
			if _, exists := cfgMap[field]; exists {
				delete(cfgMap, field)
				updated = true
			}
		}
		list[i] = item
	}
	if updated {
		return database.SetConfig(ctx, "Storages", list)
	}
	return nil
}

// BackfillCloud139CredentialsToStorages 在用户保存 Storages 时保留未修改的移动云盘真实 Authorization，防脱敏覆盖。
func BackfillCloud139CredentialsToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	var stored cloud139.Credential
	if raw, ok, err := database.GetConfig(ctx, cloud139CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.Authorization) {
		// 若 Cloud139Credentials 尚无记录而 Storages 中有明文，则反同步写入 Cloud139Credentials
		rawStorages, ok, err := database.GetConfig(ctx, "Storages")
		if err != nil || !ok || rawStorages == nil {
			return
		}
		b, err := json.Marshal(rawStorages)
		if err != nil {
			return
		}
		var list []map[string]any
		if json.Unmarshal(b, &list) != nil {
			return
		}
		for _, item := range list {
			if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
				continue
			}
			cfgMap, _ := item["config"].(map[string]any)
			if cfgMap == nil {
				continue
			}
			if auth := cloudStrVal(cfgMap["authorization"]); !isMaskedCloudSecret(auth) {
				next := cloud139.Credential{
					Authorization: cloud139.NormalizeAuthorization(auth),
					Mode:          cloud139.NormalizeMode(cloudStrVal(cfgMap["mode"])),
					RootID:        cloudStrVal(cfgMap["root_id"]),
					APIHost:       cloudStrVal(cfgMap["api_host"]),
				}
				if _, phone, _, expMs, perr := cloud139.ParseAuthorization(next.Authorization); perr == nil {
					next.Phone = phone
					next.ExpiresAt = expMs
				}
				_ = database.SetConfig(ctx, cloud139CredsConfigKey, next)
				return
			}
		}
		return
	}

	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || rawStorages == nil {
		return
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return
	}
	var list []map[string]any
	if json.Unmarshal(b, &list) != nil {
		return
	}
	changed := false
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			cfgMap = make(map[string]any)
			item["config"] = cfgMap
		}
		authVal := cloudStrVal(cfgMap["authorization"])
		if isMaskedCloudSecret(authVal) {
			cfgMap["authorization"] = stored.Authorization
			changed = true
		} else {
			norm := cloud139.NormalizeAuthorization(authVal)
			if norm != stored.Authorization {
				stored.Authorization = norm
				stored.APIHost = ""
				if _, phone, _, expMs, perr := cloud139.ParseAuthorization(norm); perr == nil {
					stored.Phone = phone
					stored.ExpiresAt = expMs
				}
				_ = database.SetConfig(ctx, cloud139CredsConfigKey, stored)
			}
		}
		if cloudStrVal(cfgMap["mode"]) == "" && stored.Mode != "" {
			cfgMap["mode"] = string(stored.Mode)
			changed = true
		}
		list[i] = item
	}
	if changed {
		_ = database.SetConfig(ctx, "Storages", list)
	}
}

func syncCloud139ToStorages(ctx context.Context, database *db.DB, cred cloud139.Credential) {
	if database == nil {
		return
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || rawStorages == nil {
		return
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return
	}
	var list []map[string]any
	if json.Unmarshal(b, &list) != nil {
		return
	}
	updated := false
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			cfgMap = make(map[string]any)
			item["config"] = cfgMap
		}
		if cred.Authorization != "" && cloudStrVal(cfgMap["authorization"]) != cred.Authorization {
			cfgMap["authorization"] = cred.Authorization
			updated = true
		}
		if cred.APIHost != "" && cloudStrVal(cfgMap["api_host"]) != cred.APIHost {
			cfgMap["api_host"] = cred.APIHost
			updated = true
		}
		if cred.Mode != "" && cloudStrVal(cfgMap["mode"]) == "" {
			cfgMap["mode"] = string(cred.Mode)
			updated = true
		}
		list[i] = item
	}
	if updated {
		_ = database.SetConfig(ctx, "Storages", list)
	}
}
