import type { ParsedMetaInfo } from '@/lib/api/types'

export type RecognizeBadgeTone = 'neutral' | 'accent' | 'ok' | 'warn'

export interface RecognizeModelBadgeInfo {
  label: string
  shortLabel: string
  tone: RecognizeBadgeTone
  tooltip: string
}

export interface RecognizeDialectBadgeInfo {
  label: string
  raw: string
  tooltip: string
}

export interface RecognizeTypeBadgeInfo {
  label: string
  tone: RecognizeBadgeTone
  tooltip?: string
}

const EXT_MODE_LABELS: Record<string, string> = {
  off: '未启用外置 TSLM',
  ingest_and_fallback: '低置信兜底模式',
  batch_all: '搜索批量识别模式',
  prefer_model: '外置模型优先模式',
  shadow_compare: '影子对比模式',
}

function formatProtocolName(proto?: string): string {
  const normalized = (proto || '').trim().toLowerCase()
  if (normalized === 'tslm_v2' || normalized === 'v2') return 'TSLM v2'
  if (normalized === 'tslm_v1' || normalized === 'v1') return 'TSLM v1'
  return 'TSLM'
}

/**
 * 解析识别引擎/模型标识：清晰区分纯内置 NeoLex v2、NeoLex + TSLM 复核一致、NeoLex + TSLM 协同融合、以及外置 TSLM 主导。
 */
export function resolveRecognizeModelBadge(
  meta?: (ParsedMetaInfo & {
    source_engine?: string
    ext_model_used?: boolean
    ext_model_applied?: boolean
    ext_model_protocol?: string
    ext_model_hash?: string
  }) | null,
  extModelMode?: string,
): RecognizeModelBadgeInfo | null {
  if (!meta) return null
  const engine = (meta.source_engine || 'neolex_v2').trim().toLowerCase()
  const protoName = formatProtocolName(meta.ext_model_protocol || engine)
  const hashNote = meta.ext_model_hash ? ` · 权重 ${meta.ext_model_hash}` : ''
  const modeKey = (extModelMode || '').trim().toLowerCase()
  const modeText = EXT_MODE_LABELS[modeKey] || ''

  if (engine === 'tslm_v2' || engine === 'tslm_v1') {
    return {
      label: `模型: ${protoName}`,
      shortLabel: protoName,
      tone: 'accent',
      tooltip: `由外置神经网络模型 ${protoName} 主导仲裁提取${hashNote}`,
    }
  }

  if (engine === 'hybrid') {
    return {
      label: `模型: NeoLex + ${protoName}`,
      shortLabel: `NeoLex + ${protoName}`,
      tone: 'accent',
      tooltip: `内置 NeoLex v2 词法引擎与外置 ${protoName} 模型协同融合（外置模型已补全或纠偏歧义字段）${hashNote}`,
    }
  }

  if (meta.ext_model_used) {
    return {
      label: `模型: NeoLex + ${protoName} 核验`,
      shortLabel: `NeoLex + ${protoName} 核验`,
      tone: 'ok',
      tooltip: `内置 NeoLex v2 解析后触发外置 ${protoName} 兜底复核，双引擎识别结论一致${hashNote}`,
    }
  }

  const modeHint =
    modeKey && modeKey !== 'off'
      ? `（当前系统配置为「${modeText}」，本条样本高置信度直出，无需请求外置模型）`
      : modeKey === 'off'
        ? '（外置 TSLM 模型当前未开启）'
        : ''

  return {
    label: '模型: NeoLex v2',
    shortLabel: 'NeoLex v2',
    tone: 'neutral',
    tooltip: `由内置零回溯词法规则引擎 NeoLex v2 毫秒级完成解析${modeHint}`,
  }
}

/**
 * 将内部词法路由方言（dialect）映射为用户友好的命名格式标签，隐藏无意义的 unknown。
 */
export function resolveRecognizeDialectBadge(dialect?: string | null): RecognizeDialectBadgeInfo | null {
  const key = (dialect || '').trim().toLowerCase()
  if (!key || key === 'unknown') return null
  switch (key) {
    case 'anime':
      return {
        label: '动漫组格式',
        raw: key,
        tooltip: '词法语法路由：动漫字幕组方括号规范 (dialect: anime)',
      }
    case 'scene':
      return {
        label: 'PT/0day 格式',
        raw: key,
        tooltip: '词法语法路由：Scene / P2P 标准点分隔规范 (dialect: scene)',
      }
    case 'domestic':
      return {
        label: '华语剧综格式',
        raw: key,
        tooltip: '词法语法路由：华语剧集 / 综艺命名规范 (dialect: domestic)',
      }
    case 'archive':
      return {
        label: '归档目录格式',
        raw: key,
        tooltip: '词法语法路由：媒体库归档目录 / 原盘路径规范 (dialect: archive)',
      }
    default:
      return {
        label: `格式: ${dialect}`,
        raw: key,
        tooltip: `词法语法路由 (${dialect})`,
      }
  }
}

/**
 * 解析媒体类型展示标签：
 * 当文件名不含单集号（如 BD 合集包）时，纯词法初判 metaType 为「未知」以避免误导查库；
 * 若元数据检索已消歧确认类型（mediaType 为电视剧/电影），优先展示已确认类型并注明来源，不再挂突兀的高亮「未知」标签。
 */
export function resolveRecognizeTypeBadge(
  metaType?: string | null,
  mediaType?: string | null,
): RecognizeTypeBadgeInfo | null {
  const lex = (metaType || '').trim()
  const resolved = (mediaType || '').trim()
  if (lex && lex !== '未知') {
    return {
      label: lex,
      tone: 'accent',
      tooltip: `文件名词法特征直接判定为${lex}`,
    }
  }
  if (resolved && resolved !== '未知') {
    return {
      label: resolved,
      tone: 'accent',
      tooltip: '文件名未含显式单集号（词法阶段留白防误判），经元数据检索消歧确认媒体类型',
    }
  }
  if (lex === '未知') {
    return {
      label: '未定类型',
      tone: 'neutral',
      tooltip: '纯文件名缺乏单集或剧场版特征且尚未匹配到元数据条目，暂无法单凭文件名区分电影或剧集合集',
    }
  }
  return null
}
