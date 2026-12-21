package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Migrate 幂等初始化全量 Schema：
// 1. 保留存量表的列类型、语义与数据，仅增补宿主所需可选状态和原始发布证据列，保障无损切回 Python 后端。
// 2. 增量维护存量表可选状态列与索引。
func (d *DB) Migrate(ctx context.Context) error {
	isPG := d.Dialect == DialectPostgres

	idPK := "INTEGER PRIMARY KEY"
	subIDPK := "INTEGER PRIMARY KEY AUTOINCREMENT" // 架构约束：subscribe 开启 sqlite_autoincrement 防主键复用
	boolFalse := "0"
	boolTrue := "1"
	if isPG {
		idPK = "BIGSERIAL PRIMARY KEY"
		subIDPK = "BIGSERIAL PRIMARY KEY"
		boolFalse = "FALSE"
		boolTrue = "TRUE"
	}

	// 注意：仅在空白库或缺失表时创建 21 张存量表，存量库中已存在的表绝不触碰任何列定义。
	legacyDDLs := []string{
		// 1. user
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "user" (
			id %s,
			name VARCHAR NOT NULL,
			email VARCHAR,
			hashed_password VARCHAR,
			is_active BOOLEAN DEFAULT %s,
			is_superuser BOOLEAN DEFAULT %s,
			avatar VARCHAR,
			is_otp BOOLEAN DEFAULT %s,
			otp_secret VARCHAR,
			settings TEXT,
			notification_identity VARCHAR(32) NOT NULL DEFAULT ''
		)`, idPK, boolTrue, boolFalse, boolFalse),
		`CREATE INDEX IF NOT EXISTS ix_user_name ON "user" (name)`,

		// 2. userconfig
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS userconfig (
			id %s,
			username VARCHAR,
			key VARCHAR,
			value TEXT,
			UNIQUE(username, key)
		)`, idPK),

		// 3. passkey
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS passkey (
			id %s,
			user_id INTEGER NOT NULL,
			credential_id VARCHAR NOT NULL UNIQUE,
			public_key TEXT NOT NULL,
			sign_count INTEGER DEFAULT 0,
			name VARCHAR DEFAULT '通行密钥',
			aaguid VARCHAR,
			created_at TIMESTAMP,
			last_used_at TIMESTAMP,
			is_active BOOLEAN DEFAULT %s,
			transports VARCHAR
		)`, idPK, boolTrue),
		`CREATE INDEX IF NOT EXISTS ix_passkey_user_id ON passkey (user_id)`,
		`CREATE INDEX IF NOT EXISTS ix_passkey_credential_id ON passkey (credential_id)`,

		// 4. mcpapikey
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS mcpapikey (
			id %s,
			user_id INTEGER NOT NULL,
			owner_identity VARCHAR(64) NOT NULL,
			key_id VARCHAR(64) NOT NULL UNIQUE,
			key_hash VARCHAR(128) NOT NULL UNIQUE,
			key_prefix VARCHAR(32) NOT NULL,
			name VARCHAR(128) NOT NULL,
			scopes TEXT NOT NULL DEFAULT '["read","subscribe","download","admin"]',
			created_at TIMESTAMP NOT NULL,
			expires_at TIMESTAMP,
			last_used_at TIMESTAMP
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_mcpapikey_user_id ON mcpapikey (user_id)`,
		`CREATE INDEX IF NOT EXISTS ix_mcpapikey_owner_identity ON mcpapikey (owner_identity)`,
		`CREATE INDEX IF NOT EXISTS ix_mcpapikey_key_hash ON mcpapikey (key_hash)`,

		// 5. site
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS site (
			id %s,
			name VARCHAR NOT NULL,
			domain VARCHAR,
			url VARCHAR NOT NULL,
			pri INTEGER DEFAULT 1,
			rss VARCHAR,
			cookie VARCHAR,
			ua VARCHAR,
			apikey VARCHAR,
			token VARCHAR,
			proxy INTEGER,
			filter VARCHAR,
			render INTEGER,
			public INTEGER,
			note TEXT,
			limit_interval INTEGER DEFAULT 0,
			limit_count INTEGER DEFAULT 0,
			limit_seconds INTEGER DEFAULT 0,
			timeout INTEGER DEFAULT 15,
			is_active BOOLEAN DEFAULT %s,
			lst_mod_date VARCHAR,
			downloader VARCHAR
		)`, idPK, boolTrue),
		`CREATE INDEX IF NOT EXISTS ix_site_domain ON site (domain)`,

		// 6. siteicon
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS siteicon (
			id %s,
			name VARCHAR NOT NULL,
			domain VARCHAR,
			url VARCHAR NOT NULL,
			base64 VARCHAR
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_siteicon_domain ON siteicon (domain)`,

		// 7. sitestatistic
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS sitestatistic (
			id %s,
			domain VARCHAR,
			success INTEGER,
			fail INTEGER,
			seconds INTEGER,
			lst_state INTEGER,
			lst_mod_date VARCHAR,
			note TEXT
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_sitestatistic_domain ON sitestatistic (domain)`,

		// 8. siteuserdata
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS siteuserdata (
			id %s,
			domain VARCHAR,
			name VARCHAR,
			username VARCHAR,
			userid VARCHAR,
			user_level VARCHAR,
			join_at VARCHAR,
			bonus REAL DEFAULT 0,
			upload REAL DEFAULT 0,
			download REAL DEFAULT 0,
			ratio REAL DEFAULT 0,
			seeding REAL DEFAULT 0,
			leeching REAL DEFAULT 0,
			seeding_size REAL DEFAULT 0,
			leeching_size REAL DEFAULT 0,
			seeding_info TEXT,
			message_unread INTEGER DEFAULT 0,
			message_unread_contents TEXT,
			err_msg VARCHAR,
			updated_day VARCHAR,
			updated_time VARCHAR
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_siteuserdata_updated_day_id ON siteuserdata (updated_day, id)`,
		`CREATE INDEX IF NOT EXISTS ix_siteuserdata_domain_updated_day_updated_time ON siteuserdata (domain, updated_day, updated_time)`,

		// 9. subscribe (SQLite 强制 AUTOINCREMENT；type 存中文 "电影"/"电视剧"；episode_group 可空三态)
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS subscribe (
			id %s,
			name VARCHAR NOT NULL,
			year VARCHAR,
			type VARCHAR,
			keyword VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			mediaid VARCHAR,
			media_source VARCHAR,
			media_id VARCHAR,
			season INTEGER,
			poster VARCHAR,
			backdrop VARCHAR,
			vote REAL,
			description VARCHAR,
			filter VARCHAR,
			include VARCHAR,
			exclude VARCHAR,
			quality VARCHAR,
			resolution VARCHAR,
			effect VARCHAR,
			total_episode INTEGER,
			start_episode INTEGER,
			lack_episode INTEGER,
			note TEXT,
			state VARCHAR NOT NULL DEFAULT 'N',
			last_update VARCHAR,
			date VARCHAR,
			username VARCHAR,
			sites TEXT,
			downloader VARCHAR,
			best_version INTEGER DEFAULT 0,
			best_version_full INTEGER DEFAULT 0,
			current_priority INTEGER,
			episode_priority TEXT,
			version_rules TEXT,
			version_progress TEXT,
			decision_summary TEXT,
			version_mode VARCHAR,
			save_path VARCHAR,
			search_imdbid INTEGER DEFAULT 0,
			skip_library_check INTEGER DEFAULT 0,
			include_variants INTEGER DEFAULT 0,
			include_variant_types TEXT,
			manual_total_episode INTEGER DEFAULT 0,
			custom_words VARCHAR,
			media_category VARCHAR,
			filter_groups TEXT,
			episode_group VARCHAR
		)`, subIDPK),
		`CREATE INDEX IF NOT EXISTS ix_subscribe_name ON subscribe (name)`,
		`CREATE INDEX IF NOT EXISTS ix_subscribe_tmdbid ON subscribe (tmdbid)`,
		`CREATE INDEX IF NOT EXISTS ix_subscribe_state ON subscribe (state)`,
		`CREATE INDEX IF NOT EXISTS ix_subscribe_type_date ON subscribe (type, date)`,
		`CREATE INDEX IF NOT EXISTS ix_subscribe_media_identity ON subscribe (media_source, media_id)`,

		// 10. subscribehistory
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS subscribehistory (
			id %s,
			name VARCHAR NOT NULL,
			year VARCHAR,
			type VARCHAR,
			keyword VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			mediaid VARCHAR,
			media_source VARCHAR,
			media_id VARCHAR,
			season INTEGER,
			poster VARCHAR,
			backdrop VARCHAR,
			vote REAL,
			description VARCHAR,
			filter VARCHAR,
			include VARCHAR,
			exclude VARCHAR,
			quality VARCHAR,
			resolution VARCHAR,
			effect VARCHAR,
			total_episode INTEGER,
			start_episode INTEGER,
			date VARCHAR,
			username VARCHAR,
			sites TEXT,
			best_version INTEGER DEFAULT 0,
			best_version_full INTEGER DEFAULT 0,
			episode_priority TEXT,
			version_rules TEXT,
			version_progress TEXT,
			version_mode VARCHAR,
			save_path VARCHAR,
			search_imdbid INTEGER DEFAULT 0,
			custom_words VARCHAR,
			media_category VARCHAR,
			filter_groups TEXT,
			episode_group VARCHAR
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_subscribehistory_type_date ON subscribehistory (type, date)`,
		`CREATE INDEX IF NOT EXISTS ix_subscribehistory_media_identity ON subscribehistory (media_source, media_id)`,

		// 11. downloadhistory
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS downloadhistory (
			id %s,
			path VARCHAR NOT NULL,
			type VARCHAR NOT NULL,
			title VARCHAR NOT NULL,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			media_source VARCHAR,
			media_id VARCHAR,
			seasons VARCHAR,
			episodes VARCHAR,
			image VARCHAR,
			poster VARCHAR,
			downloader VARCHAR,
			download_hash VARCHAR,
			torrent_name VARCHAR,
			torrent_description VARCHAR,
			torrent_publish_date VARCHAR,
			torrent_site VARCHAR,
			userid VARCHAR,
			username VARCHAR,
			channel VARCHAR,
			date VARCHAR,
			note TEXT,
			subscribe_id INTEGER,
			version_rule_id VARCHAR,
			version_settings TEXT,
			media_category VARCHAR,
			episode_group VARCHAR,
			custom_words VARCHAR
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_downloadhistory_path ON downloadhistory (path)`,
		`CREATE INDEX IF NOT EXISTS ix_downloadhistory_download_hash_date ON downloadhistory (download_hash, date)`,
		`CREATE INDEX IF NOT EXISTS ix_downloadhistory_date_id ON downloadhistory (date, id)`,
		`CREATE INDEX IF NOT EXISTS ix_downloadhistory_media_identity ON downloadhistory (media_source, media_id)`,

		// 12. downloadfiles
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS downloadfiles (
			id %s,
			downloader VARCHAR,
			download_hash VARCHAR,
			fullpath VARCHAR,
			savepath VARCHAR,
			filepath VARCHAR,
			torrentname VARCHAR,
			state INTEGER NOT NULL DEFAULT 1
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_downloadfiles_download_hash_state ON downloadfiles (download_hash, state)`,
		`CREATE INDEX IF NOT EXISTS ix_downloadfiles_fullpath_id ON downloadfiles (fullpath, id)`,

		// 13. downloadfailure
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS downloadfailure (
			id %s,
			fingerprint VARCHAR NOT NULL,
			type VARCHAR,
			title VARCHAR,
			year VARCHAR,
			tmdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			media_source VARCHAR,
			media_id VARCHAR,
			seasons VARCHAR,
			episodes VARCHAR,
			site INTEGER,
			site_name VARCHAR,
			torrent_id VARCHAR,
			torrent_name VARCHAR,
			torrent_size REAL,
			downloader VARCHAR,
			source VARCHAR,
			error_message VARCHAR,
			retry_count INTEGER DEFAULT 0,
			first_failed_at VARCHAR,
			last_failed_at VARCHAR,
			next_retry_at VARCHAR
		)`, idPK),
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_downloadfailure_fingerprint ON downloadfailure (fingerprint)`,
		`CREATE INDEX IF NOT EXISTS ix_downloadfailure_next_retry_at ON downloadfailure (next_retry_at)`,

		// 14. transferhistory (架构铁律：零改列，SQLite 开启 AUTOINCREMENT 防清空/删库后主键复用)
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS transferhistory (
			id %s,
			src VARCHAR,
			src_storage VARCHAR,
			src_fileitem TEXT,
			dest VARCHAR,
			dest_storage VARCHAR,
			dest_fileitem TEXT,
			mode VARCHAR,
			type VARCHAR,
			category VARCHAR,
			title VARCHAR,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			media_source VARCHAR,
			media_id VARCHAR,
			seasons VARCHAR,
			episodes VARCHAR,
			image VARCHAR,
			downloader VARCHAR,
			download_hash VARCHAR,
			status BOOLEAN DEFAULT %s,
			errmsg VARCHAR,
			date VARCHAR,
			files TEXT,
			episode_group VARCHAR
		)`, subIDPK, boolTrue),
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_src ON transferhistory (src)`,
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_download_hash ON transferhistory (download_hash)`,
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_status_date ON transferhistory (status, date)`,
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_date_id ON transferhistory (date, id)`,
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_media_identity ON transferhistory (media_source, media_id)`,
		`CREATE INDEX IF NOT EXISTS ix_transferhistory_tmdbid_type_status_date ON transferhistory (tmdbid, type, status, date)`,

		// 15. workflow
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workflow (
			id %s,
			name VARCHAR NOT NULL,
			description VARCHAR,
			timer VARCHAR,
			trigger_type VARCHAR DEFAULT 'timer',
			event_type VARCHAR,
			event_conditions TEXT,
			state VARCHAR NOT NULL DEFAULT 'W',
			current_action VARCHAR,
			result VARCHAR,
			run_count INTEGER DEFAULT 0,
			actions TEXT,
			flows TEXT,
			context TEXT,
			execution_config TEXT,
			execution_state TEXT,
			add_time VARCHAR,
			last_time VARCHAR
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_workflow_name ON workflow (name)`,
		`CREATE INDEX IF NOT EXISTS ix_workflow_trigger_type_state ON workflow (trigger_type, state)`,

		// 16. schedulerhistory
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS schedulerhistory (
			id %s,
			job_id VARCHAR NOT NULL,
			name VARCHAR,
			provider VARCHAR,
			status VARCHAR NOT NULL,
			success INTEGER NOT NULL DEFAULT 0,
			started_at VARCHAR,
			finished_at VARCHAR NOT NULL,
			error TEXT
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_schedulerhistory_job_finished ON schedulerhistory (job_id, finished_at)`,
		`CREATE INDEX IF NOT EXISTS ix_schedulerhistory_finished ON schedulerhistory (finished_at)`,

		// 17. mediaserveritem (关键约束：tvdbid 为 VARCHAR 字符串列！)
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS mediaserveritem (
			id %s,
			server VARCHAR,
			library VARCHAR,
			item_id VARCHAR,
			item_type VARCHAR,
			title VARCHAR,
			original_title VARCHAR,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid VARCHAR,
			path VARCHAR,
			seasoninfo TEXT,
			note TEXT,
			lst_mod_date VARCHAR
		)`, idPK),
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_mediaserveritem_server_item_id ON mediaserveritem (server, item_id)`,
		`CREATE INDEX IF NOT EXISTS ix_mediaserveritem_tmdbid_item_type ON mediaserveritem (tmdbid, item_type)`,
		`CREATE INDEX IF NOT EXISTS ix_mediaserveritem_tvdbid ON mediaserveritem (tvdbid)`,
		`CREATE INDEX IF NOT EXISTS ix_mediaserveritem_imdbid ON mediaserveritem (imdbid)`,
		`CREATE INDEX IF NOT EXISTS ix_mediaserveritem_imdbid_lower_item_type ON mediaserveritem (LOWER(COALESCE(imdbid, '')), item_type)`,
		`CREATE INDEX IF NOT EXISTS ix_mediaserveritem_server_library ON mediaserveritem (server, library)`,

		// 18. message
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS message (
			id %s,
			channel VARCHAR,
			source VARCHAR,
			mtype VARCHAR,
			title VARCHAR,
			text VARCHAR,
			image VARCHAR,
			link VARCHAR,
			userid VARCHAR,
			reg_time VARCHAR,
			action INTEGER,
			note TEXT
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_message_reg_time_id ON message (reg_time, id)`,

		// 19. plugindata
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS plugindata (
			id %s,
			plugin_id VARCHAR NOT NULL,
			key VARCHAR NOT NULL,
			value TEXT
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_plugindata_plugin_id_key ON plugindata (plugin_id, key)`,

		// 20. systemconfig
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS systemconfig (
			id %s,
			key VARCHAR,
			value TEXT
		)`, idPK),
		`CREATE INDEX IF NOT EXISTS ix_systemconfig_key ON systemconfig (key)`,

		// 21. alembic_version
		`CREATE TABLE IF NOT EXISTS alembic_version (
			version_num VARCHAR(32) NOT NULL PRIMARY KEY
		)`,
	}

	// 拆分表创建与存量表可选索引：
	// 1) 在原子事务内完成全部 21 存量表（CREATE TABLE IF NOT EXISTS）创建。
	// 2) 存量表补充索引逐条独立执行，遇到存量旧库列缺失安全忽略。
	var legacyTableDDLs, legacyIndexDDLs []string
	for _, ddl := range legacyDDLs {
		trimmed := strings.ToUpper(strings.TrimSpace(ddl))
		if strings.HasPrefix(trimmed, "CREATE INDEX") || strings.HasPrefix(trimmed, "CREATE UNIQUE INDEX") {
			legacyIndexDDLs = append(legacyIndexDDLs, ddl)
		} else {
			legacyTableDDLs = append(legacyTableDDLs, ddl)
		}
	}
	legacyIndexDDLs = append(legacyIndexDDLs,
		`CREATE INDEX IF NOT EXISTS ix_subscribehistory_tmdbid ON subscribehistory (tmdbid)`,
	)

	if err := d.WithTx(ctx, func(tx *Tx) error {
		for _, ddl := range legacyTableDDLs {
			if _, err := tx.Exec(ctx, ddl); err != nil {
				return fmt.Errorf("初始化存量兼容表失败: %w\nSQL: %s", err, ddl)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// Optional original publication evidence; never derive it from download time.
	if _, err := d.Exec(ctx, `ALTER TABLE downloadhistory ADD COLUMN torrent_publish_date VARCHAR`); err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "duplicate column") && !strings.Contains(msg, "already exists") && !strings.Contains(msg, "42701") {
			return fmt.Errorf("维护 downloadhistory.torrent_publish_date 失败: %w", err)
		}
	}

	for _, idxDDL := range legacyIndexDDLs {
		if _, err := d.Exec(ctx, idxDDL); err != nil {
			msg := strings.ToLower(err.Error())
			// 兼容不同历史版本的存量库（SQLite "no such column" / PostgreSQL "does not exist" / 42703）
			if strings.Contains(msg, "no such column") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "42703") {
				continue
			}
			return fmt.Errorf("初始化存量表索引失败: %w\nSQL: %s", err, idxDDL)
		}
	}

	// BUG-P1-02 根治迁移：对 userconfig / plugindata / systemconfig / sitestatistic 先幂等清理历史重复行，
	// 再确保唯一索引就位，支撑 SQLite 3.24+ 与 PostgreSQL 17 原子 ON CONFLICT DO UPDATE（兼容 LegacyPythonMigratedSchema）。
	if err := d.dedupeAndEnsureUniqueIndexes(ctx); err != nil {
		return err
	}

	if err := d.ensurePostgresPatternOpsIndexes(ctx); err != nil {
		return fmt.Errorf("初始化 PostgreSQL 前缀模式索引失败: %w", err)
	}

	// 增量维护 mcpapikey.scopes 权限范围列（兼容旧版无 scopes 列的存量库）
	if _, err := d.Exec(ctx, `ALTER TABLE mcpapikey ADD COLUMN scopes TEXT NOT NULL DEFAULT '["read","subscribe","download","admin"]'`); err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "duplicate column") && !strings.Contains(msg, "already exists") && !strings.Contains(msg, "42701") {
			return fmt.Errorf("扩展 mcpapikey.scopes 失败: %w", err)
		}
	}

	// 增量维护 downloadhistory.subscribe_id 与 version_rule_id 列（兼容最老存量库，SQLite & PostgreSQL 通用）
	for _, ddl := range []string{
		`ALTER TABLE downloadhistory ADD COLUMN subscribe_id INTEGER`,
		`ALTER TABLE downloadhistory ADD COLUMN version_rule_id VARCHAR`,
	} {
		if _, err := d.Exec(ctx, ddl); err != nil {
			msg := strings.ToLower(err.Error())
			if !strings.Contains(msg, "duplicate column") && !strings.Contains(msg, "already exists") && !strings.Contains(msg, "42701") {
				return fmt.Errorf("扩展 downloadhistory 订阅关联列失败: %w", err)
			}
		}
	}

	// Issue #141 根治迁移：SQLite 存量老表安全升级为 AUTOINCREMENT 并对齐 sqlite_sequence 高水位（防止清空后新 ID 从 1 复用撞车）。
	if err := d.upgradeTransferHistorySQLiteAutoIncrement(ctx); err != nil {
		return fmt.Errorf("升级 transferhistory 主键防复用失败: %w", err)
	}
	return nil
}

// postgresPatternOpsIndexDDLs 生成 PostgreSQL 17 前缀 LIKE ? ESCAPE '\' 查询所需的 *_pattern_ops 索引 DDL。
// transferSrcIsText 控制存量表 transferhistory.src 选用 text_pattern_ops 还是 varchar_pattern_ops（防止 PG17 42804 类型不匹配）。
func postgresPatternOpsIndexDDLs(transferSrcIsText bool) []string {
	transferOps := "varchar_pattern_ops"
	if transferSrcIsText {
		transferOps = "text_pattern_ops"
	}
	return []string{
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS ix_transferhistory_src_pattern ON transferhistory (src %s)`, transferOps),
	}
}

func (d *DB) ensurePostgresPatternOpsIndexes(ctx context.Context) error {
	if d == nil || d.Dialect != DialectPostgres {
		return nil
	}
	var srcDataType string
	_ = d.QueryRow(ctx, `
		SELECT LOWER(COALESCE(data_type, ''))
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'transferhistory'
		  AND column_name = 'src'
		LIMIT 1
	`).Scan(&srcDataType)
	for _, ddl := range postgresPatternOpsIndexDDLs(srcDataType == "text") {
		if _, err := d.Exec(ctx, ddl); err != nil {
			msg := strings.ToLower(err.Error())
			if strings.Contains(msg, "no such column") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "42703") {
				continue
			}
			return fmt.Errorf("%w\nSQL: %s", err, ddl)
		}
	}
	return nil
}

type sqliteTableColInfo struct {
	name      string
	colType   string
	notNull   int
	dfltValue sql.NullString
	pk        int
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// upgradeTransferHistorySQLiteAutoIncrement 幂等升级存量无 AUTOINCREMENT 的 SQLite transferhistory 表，
// 100% 保留原有列定义、数据、索引与触发器，并推进 sqlite_sequence 至历史最大 ID 以上。
func (d *DB) upgradeTransferHistorySQLiteAutoIncrement(ctx context.Context) error {
	if d == nil || d.Dialect != DialectSQLite {
		return nil
	}

	var tableSQL string
	err := d.QueryRowWrite(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = 'transferhistory'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(tableSQL) == "" {
		return nil
	}
	if err != nil {
		return err
	}

	upperSQL := strings.ToUpper(tableSQL)
	hasAutoInc := strings.Contains(upperSQL, "AUTOINCREMENT")

	var (
		cols        []sqliteTableColInfo
		indexDDLs   []string
		triggerDDLs []string
		canRebuild  bool
	)
	if !hasAutoInc {
		// 仅在表结构不含特殊表级约束时动态按 PRAGMA table_info 安全重建，100% 兼容 Go 建表与 Python SQLAlchemy 存量表
		hasSpecialConstraint := strings.Contains(upperSQL, "WITHOUT ROWID") ||
			strings.Contains(upperSQL, "GENERATED ALWAYS") ||
			strings.Contains(upperSQL, "FOREIGN KEY") ||
			strings.Contains(upperSQL, "UNIQUE") ||
			strings.Contains(upperSQL, "CHECK(") ||
			strings.Contains(upperSQL, "CHECK (")

		if !hasSpecialConstraint {
			colRows, qerr := d.WritePool.QueryContext(ctx, `PRAGMA table_info(transferhistory)`)
			if qerr != nil {
				return qerr
			}
			var idColIdx = -1
			var pkCount int
			for colRows.Next() {
				var cid int
				var c sqliteTableColInfo
				if serr := colRows.Scan(&cid, &c.name, &c.colType, &c.notNull, &c.dfltValue, &c.pk); serr != nil {
					_ = colRows.Close()
					return serr
				}
				if c.pk > 0 {
					pkCount++
					if strings.EqualFold(c.name, "id") && strings.Contains(strings.ToUpper(c.colType), "INT") {
						idColIdx = len(cols)
					}
				}
				cols = append(cols, c)
			}
			colErr := colRows.Err()
			_ = colRows.Close()
			if colErr != nil {
				return colErr
			}

			if pkCount == 1 && idColIdx >= 0 && len(cols) > 0 {
				canRebuild = true
				for _, objType := range []string{"index", "trigger"} {
					objRows, oerr := d.WritePool.QueryContext(ctx,
						`SELECT sql FROM sqlite_master WHERE type = ? AND tbl_name = 'transferhistory' AND sql IS NOT NULL`,
						objType,
					)
					if oerr != nil {
						return oerr
					}
					for objRows.Next() {
						var ddl string
						if serr := objRows.Scan(&ddl); serr != nil {
							_ = objRows.Close()
							return serr
						}
						if strings.TrimSpace(ddl) != "" {
							if objType == "index" {
								indexDDLs = append(indexDDLs, ddl)
							} else {
								triggerDDLs = append(triggerDDLs, ddl)
							}
						}
					}
					oRowsErr := objRows.Err()
					_ = objRows.Close()
					if oRowsErr != nil {
						return oRowsErr
					}
				}
			}
		}
	}

	return d.WithTx(ctx, func(tx *Tx) error {
		var maxHistID int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM transferhistory`).Scan(&maxHistID); err != nil {
			return err
		}
		highWater := maxHistID

		if !hasAutoInc && canRebuild {
			const tmpTable = "__transferhistory_autoinc_tmp"
			colDefs := make([]string, 0, len(cols))
			quotedCols := make([]string, 0, len(cols))
			for _, c := range cols {
				qName := quoteSQLiteIdent(c.name)
				quotedCols = append(quotedCols, qName)
				if c.pk == 1 && strings.EqualFold(c.name, "id") {
					colDefs = append(colDefs, qName+` INTEGER PRIMARY KEY AUTOINCREMENT`)
					continue
				}
				var b strings.Builder
				b.WriteString(qName)
				if t := strings.TrimSpace(c.colType); t != "" {
					b.WriteByte(' ')
					b.WriteString(t)
				}
				if c.notNull != 0 {
					b.WriteString(" NOT NULL")
				}
				if c.dfltValue.Valid {
					b.WriteString(" DEFAULT ")
					b.WriteString(c.dfltValue.String)
				}
				colDefs = append(colDefs, b.String())
			}

			if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+tmpTable); err != nil {
				return err
			}
			createTmpSQL := `CREATE TABLE ` + tmpTable + ` (` + strings.Join(colDefs, ", ") + `)`
			if _, err := tx.Exec(ctx, createTmpSQL); err != nil {
				return fmt.Errorf("创建临时表 %s 失败: %w", tmpTable, err)
			}
			colList := strings.Join(quotedCols, ", ")
			copySQL := `INSERT INTO ` + tmpTable + ` (` + colList + `) SELECT ` + colList + ` FROM transferhistory`
			if _, err := tx.Exec(ctx, copySQL); err != nil {
				return fmt.Errorf("迁移 transferhistory 数据至 AUTOINCREMENT 表失败: %w", err)
			}
			if _, err := tx.Exec(ctx, `DROP TABLE transferhistory`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `ALTER TABLE `+tmpTable+` RENAME TO transferhistory`); err != nil {
				return err
			}
			for _, ddl := range indexDDLs {
				if _, err := tx.Exec(ctx, ddl); err != nil {
					return fmt.Errorf("重建 transferhistory 索引失败: %w\nSQL: %s", err, ddl)
				}
			}
			for _, ddl := range triggerDDLs {
				if _, err := tx.Exec(ctx, ddl); err != nil {
					return fmt.Errorf("重建 transferhistory 触发器失败: %w\nSQL: %s", err, ddl)
				}
			}
			hasAutoInc = true
		}

		if hasAutoInc && highWater > 0 {
			var seqTableExists int
			if err := tx.QueryRow(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).Scan(&seqTableExists); err == nil && seqTableExists > 0 {
				var curSeq int64
				seqErr := tx.QueryRow(ctx, `SELECT seq FROM sqlite_sequence WHERE name = 'transferhistory'`).Scan(&curSeq)
				switch {
				case errors.Is(seqErr, sql.ErrNoRows):
					if _, err := tx.Exec(ctx, `INSERT INTO sqlite_sequence (name, seq) VALUES ('transferhistory', ?)`, highWater); err != nil {
						return err
					}
				case seqErr == nil:
					if curSeq < highWater {
						if _, err := tx.Exec(ctx, `UPDATE sqlite_sequence SET seq = ? WHERE name = 'transferhistory'`, highWater); err != nil {
							return err
						}
					}
				default:
					return seqErr
				}
			}
		}
		return nil
	})
}

func isMissingColumnOrTableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") ||
		strings.Contains(msg, "no such table") ||
		strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "42703") ||
		strings.Contains(msg, "42p01")
}

// dedupeAndEnsureUniqueIndexes 幂等清理存量重复行并为 4 张高频键值/统计表建立唯一索引，
// 确保 SQLite 与 PostgreSQL 17（含 LegacyPythonMigratedSchema）均支持原子 ON CONFLICT DO UPDATE。
func (d *DB) dedupeAndEnsureUniqueIndexes(ctx context.Context) error {
	if d == nil {
		return nil
	}

	type simpleUniqueSpec struct {
		name      string
		dedupeSQL string
		indexSQL  string
	}
	specs := []simpleUniqueSpec{
		{
			name: "userconfig(username, key)",
			dedupeSQL: `DELETE FROM userconfig WHERE EXISTS (
				SELECT 1 FROM userconfig u2
				WHERE u2.username = userconfig.username
				  AND u2.key = userconfig.key
				  AND u2.id > userconfig.id
			)`,
			indexSQL: `CREATE UNIQUE INDEX IF NOT EXISTS ux_userconfig_username_key ON userconfig (username, key)`,
		},
		{
			name: "plugindata(plugin_id, key)",
			dedupeSQL: `DELETE FROM plugindata WHERE EXISTS (
				SELECT 1 FROM plugindata p2
				WHERE p2.plugin_id = plugindata.plugin_id
				  AND p2.key = plugindata.key
				  AND p2.id > plugindata.id
			)`,
			indexSQL: `CREATE UNIQUE INDEX IF NOT EXISTS ux_plugindata_plugin_id_key ON plugindata (plugin_id, key)`,
		},
		{
			name: "systemconfig(key)",
			dedupeSQL: `DELETE FROM systemconfig WHERE EXISTS (
				SELECT 1 FROM systemconfig s2
				WHERE s2.key = systemconfig.key
				  AND s2.id > systemconfig.id
			)`,
			indexSQL: `CREATE UNIQUE INDEX IF NOT EXISTS ux_systemconfig_key ON systemconfig (key)`,
		},
	}

	for _, sp := range specs {
		if _, err := d.Exec(ctx, sp.dedupeSQL); err != nil {
			if isMissingColumnOrTableErr(err) {
				continue
			}
			return fmt.Errorf("清理 %s 历史重复行失败: %w", sp.name, err)
		}
		if _, err := d.Exec(ctx, sp.indexSQL); err != nil {
			if isMissingColumnOrTableErr(err) {
				continue
			}
			return fmt.Errorf("创建 %s 唯一索引失败: %w", sp.name, err)
		}
	}

	if err := d.dedupeAndNormalizeSiteStatistic(ctx); err != nil {
		return err
	}
	if _, err := d.Exec(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS ux_sitestatistic_domain ON sitestatistic (domain)`); err != nil {
		if !isMissingColumnOrTableErr(err) {
			return fmt.Errorf("创建 sitestatistic(domain) 唯一索引失败: %w", err)
		}
	}
	return nil
}

// dedupeAndNormalizeSiteStatistic 将 sitestatistic.domain 归一化为去空白小写并合并历史重复行：
// 保留最新 lst_mod_date（同时间保留最大 id）行的状态与 note，累加同域名所有行的 success/fail 计数，
// 避免修改 LegacyPythonMigratedSchema 中的原生 JSON note 列，且完全幂等。
func (d *DB) dedupeAndNormalizeSiteStatistic(ctx context.Context) error {
	type statMergeRow struct {
		id         int64
		rawDomain  string
		normDomain string
		success    int
		fail       int
		seconds    int
		lstModDate string
	}

	err := d.WithTx(ctx, func(tx *Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, domain, COALESCE(success, 0), COALESCE(fail, 0), COALESCE(seconds, 0), COALESCE(lst_mod_date, '')
			FROM sitestatistic
			WHERE domain IS NOT NULL
			ORDER BY id ASC
		`)
		if err != nil {
			return err
		}
		var all []statMergeRow
		for rows.Next() {
			var r statMergeRow
			if serr := rows.Scan(&r.id, &r.rawDomain, &r.success, &r.fail, &r.seconds, &r.lstModDate); serr != nil {
				_ = rows.Close()
				return serr
			}
			r.normDomain = strings.ToLower(strings.TrimSpace(r.rawDomain))
			all = append(all, r)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return rowsErr
		}
		if len(all) == 0 {
			return nil
		}

		groups := make(map[string][]statMergeRow, len(all))
		order := make([]string, 0, len(all))
		for _, r := range all {
			if _, exists := groups[r.normDomain]; !exists {
				order = append(order, r.normDomain)
			}
			groups[r.normDomain] = append(groups[r.normDomain], r)
		}

		for _, normDom := range order {
			grp := groups[normDom]
			if len(grp) == 1 && grp[0].rawDomain == normDom {
				continue
			}

			keeperIdx := 0
			totalSuccess := 0
			totalFail := 0
			for i, item := range grp {
				totalSuccess += item.success
				totalFail += item.fail
				cur := grp[keeperIdx]
				if item.lstModDate > cur.lstModDate || (item.lstModDate == cur.lstModDate && item.id > cur.id) {
					keeperIdx = i
				}
			}
			keeper := grp[keeperIdx]
			bestSeconds := keeper.seconds
			if bestSeconds <= 0 {
				var bestSecMod string
				var bestSecID int64
				for _, item := range grp {
					if item.seconds <= 0 {
						continue
					}
					if bestSeconds <= 0 || item.lstModDate > bestSecMod || (item.lstModDate == bestSecMod && item.id > bestSecID) {
						bestSeconds = item.seconds
						bestSecMod = item.lstModDate
						bestSecID = item.id
					}
				}
			}

			// 先删除多余重复行，再归一更新保留行，防止更新 domain 时撞到已有唯一索引
			for i, item := range grp {
				if i == keeperIdx {
					continue
				}
				if _, derr := tx.Exec(ctx, `DELETE FROM sitestatistic WHERE id = ?`, item.id); derr != nil {
					return derr
				}
			}
			if _, uerr := tx.Exec(ctx,
				`UPDATE sitestatistic SET domain = ?, success = ?, fail = ?, seconds = ? WHERE id = ?`,
				normDom, totalSuccess, totalFail, bestSeconds, keeper.id,
			); uerr != nil {
				return uerr
			}
		}
		return nil
	})
	if err != nil {
		if isMissingColumnOrTableErr(err) {
			return nil
		}
		return fmt.Errorf("归一合并 sitestatistic 历史重复行失败: %w", err)
	}
	return nil
}
