package main

import (
	"context"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type autoDeleteMovedTorrentInput = chain.AutoDeleteMovedTorrentInput

func releaseSubscribeLeasesForMovedTorrent(subChain *chain.SubscribeChain, inputHash, targetHash string, item downloader.TorrentItem) {
	chain.ReleaseSubscribeLeasesForMovedTorrent(subChain, inputHash, targetHash, item)
}

func makeMoveCleanupDeps(ctx context.Context, deps transferJobDeps) chain.MoveCleanupDeps {
	var excludeMatcher *chain.TransferExcludeMatcher
	if deps.DB != nil {
		excludeMatcher = chain.LoadTransferExcludeMatcher(ctx, deps.DB, asSlogLogger(deps.Logger))
	}
	return chain.MoveCleanupDeps{
		Downloader:     deps.Downloader,
		SubscribeChain: deps.SubscribeChain,
		ExcludeMatcher: excludeMatcher,
		Logger:         deps.Logger,
	}
}

// tryAutoDeleteMovedTorrent 在 move 整理全正片成功移走后，经由 Fail-Closed 磁盘核验与全下载器同路径辅种保护，
// 安全删除原下载任务及残留无害杂项，并按 SourceRoot / DownloadRoot 边界回收空下载子目录。
// 返回 true 表示原下载任务已成功删除并完成收尾；返回 false 时调用方应回退仅贴「已整理」标签并释放租约。
func tryAutoDeleteMovedTorrent(ctx context.Context, deps transferJobDeps, in autoDeleteMovedTorrentInput) bool {
	return chain.AutoDeleteMovedTorrent(ctx, makeMoveCleanupDeps(ctx, deps), in).Deleted
}

// tryAutoDeleteMovedTorrentWithResult 返回删种结果及跳过原因，供目录监控与续跑重试精准判断是否补贴「已整理」标签。
func tryAutoDeleteMovedTorrentWithResult(ctx context.Context, deps transferJobDeps, in autoDeleteMovedTorrentInput) chain.AutoDeleteMovedTorrentResult {
	return chain.AutoDeleteMovedTorrent(ctx, makeMoveCleanupDeps(ctx, deps), in)
}

// tryAutoDeleteMovedTorrentsBySrcPaths 供目录监控在 move 整理后按源文件反查并安全清理对应下载任务。
func tryAutoDeleteMovedTorrentsBySrcPaths(
	ctx context.Context,
	deps transferJobDeps,
	candidates []chain.MovedSrcCandidate,
	localRoot string,
	tagOnCrossSeed bool,
) int {
	return chain.AutoDeleteMovedTorrentsBySrcPaths(ctx, makeMoveCleanupDeps(ctx, deps), candidates, localRoot, tagOnCrossSeed)
}

// compile-time check ensuring domain.MediaType stays referenced if type alias changes.
var _ domain.MediaType
