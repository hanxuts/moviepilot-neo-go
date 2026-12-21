import type { QueryClient } from '@tanstack/react-query'

/** 跨页共享的标准 React Query 键常量，避免同接口因 queryKey 分裂导致重复请求或更新滞后。 */
export const SUBSCRIBE_LIST_QUERY_KEY = ['subscribe', 'list'] as const
export const SUBSCRIBE_CALENDAR_QUERY_KEY = ['subscribe', 'calendar'] as const
export const ACTIVE_DOWNLOADS_QUERY_KEY = ['download', 'tasks', ''] as const
export const LOGGING_SCOPES_QUERY_KEY = ['logging', 'scopes'] as const
export const SITES_LIST_QUERY_KEY = ['sites'] as const
export const SITES_STATISTIC_QUERY_KEY = ['sites', 'statistic'] as const

/**
 * 订阅数据变更后统一失效全部跨页消费方（订阅列表/卡片标记/顶栏快搜/仪表盘/播出日历/统计概览）。
 */
export function invalidateSubscribeQueries(queryClient: QueryClient): Promise<void[]> {
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: ['subscribe'] }),
    queryClient.invalidateQueries({ queryKey: ['subscribes'] }),
    queryClient.invalidateQueries({ queryKey: ['navbar', 'subscribes'] }),
    queryClient.invalidateQueries({ queryKey: ['dashboard', 'statistic'] }),
  ])
}

/**
 * 站点配置或状态变更后统一失效跨页消费方（站点管理/站点统计/仪表盘/订阅表单/搜索选站/系统设置）。
 */
export function invalidateSiteQueries(
  queryClient: QueryClient,
  scope: 'all' | 'statistic' | 'userdata' = 'all',
): Promise<void[]> {
  if (scope === 'statistic') {
    return Promise.all([
      queryClient.invalidateQueries({ queryKey: SITES_STATISTIC_QUERY_KEY }),
      queryClient.invalidateQueries({ queryKey: ['dashboard', 'siteStats'] }),
    ])
  }
  if (scope === 'userdata') {
    return Promise.all([queryClient.invalidateQueries({ queryKey: ['sites', 'userdata'] })])
  }
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: SITES_LIST_QUERY_KEY }),
    queryClient.invalidateQueries({ queryKey: ['site'] }),
    queryClient.invalidateQueries({ queryKey: ['dashboard', 'siteStats'] }),
    queryClient.invalidateQueries({ queryKey: ['search', 'active-sites-count'] }),
    queryClient.invalidateQueries({ queryKey: ['search', 'dialog', 'sites'] }),
  ])
}

/**
 * 下载任务变更后统一失效跨页消费方（下载管理/顶栏与移动端徽点/仪表盘活跃下载与下载器速度）。
 */
export function invalidateDownloadQueries(queryClient: QueryClient): Promise<void[]> {
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: ['download'] }),
    queryClient.invalidateQueries({ queryKey: ['dashboard', 'activeDownloads'] }),
    queryClient.invalidateQueries({ queryKey: ['dashboard', 'downloader'] }),
  ])
}
