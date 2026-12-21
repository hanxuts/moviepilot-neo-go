import type { NeoLogRecord } from '@/lib/api/types'

export interface LogActionHint {
  title: string
  actionLabel: string
  to: string
}

/**
 * 根据日志所属板块与正文关键字，生成可直达处置的配置/排查入口，避免用户面对报错只能乾看或清空。
 */
export function resolveLogTroubleshootingHint(rec: NeoLogRecord): LogActionHint | null {
  const scope = (rec.scope || '').toLowerCase()
  const msg = (rec.msg || rec.message || '').toLowerCase()
  const fieldsText = rec.fields ? JSON.stringify(rec.fields).toLowerCase() : ''
  const combined = `${msg} ${fieldsText}`

  if (
    scope === 'download' ||
    combined.includes('qbittorrent') ||
    combined.includes('transmission') ||
    combined.includes('403 forbidden')
  ) {
    return {
      title: '下载器连接或鉴权失败（常见于主机地址、账号密码变更或路径映射不一致）。',
      actionLabel: '检查下载器配置',
      to: '/settings?tab=system&section=sec-system-downloaders',
    }
  }

  if (
    combined.includes('站点') ||
    combined.includes('cookie') ||
    combined.includes('代理') ||
    combined.includes('proxy') ||
    combined.includes('cloudflare') ||
    scope === 'search'
  ) {
    return {
      title: '站点请求或代理链路受阻，可在站点管理测试连通性与更新 Cookie。',
      actionLabel: '检查站点与代理',
      to: '/sites',
    }
  }

  if (scope === 'mediaserver' || combined.includes('emby') || combined.includes('plex') || combined.includes('jellyfin') || combined.includes('ugreen') || combined.includes('绿联')) {
    return {
      title: '媒体服务器连通或刷新失败，请检查媒体服主机地址、账号密码或 API Key。',
      actionLabel: '检查媒体服务器',
      to: '/settings?tab=system&section=sec-system-mediaservers',
    }
  }

  if (scope === 'notification' || combined.includes('telegram') || combined.includes('推送')) {
    return {
      title: '消息通知发送受阻，请确认推送开关、代理出口与 Bot 凭据配置。',
      actionLabel: '检查通知渠道',
      to: '/settings?tab=notification',
    }
  }

  if (scope === 'transfer' || scope === 'metadata') {
    return {
      title: '识别或整理环节异常，可检查目录整理规则或前往媒体整理台重试。',
      actionLabel: '前往媒体整理',
      to: '/history',
    }
  }

  if (scope === 'subscribe') {
    return {
      title: '订阅追更处理遇到异常，可查看订阅规则与站点绑定配置。',
      actionLabel: '查看订阅列表',
      to: '/subscribe/tv',
    }
  }

  if (scope === 'workflow') {
    return {
      title: '工作流节点执行异常，建议检查流程编排与节点参数。',
      actionLabel: '打开工作流',
      to: '/workflows',
    }
  }

  return null
}
