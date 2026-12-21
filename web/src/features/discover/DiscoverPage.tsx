import { useEffect, useMemo, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import {
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Calendar,
  CalendarCheck2,
  CalendarClock,
  Check,
  ChevronDown,
  Film,
  Filter,
  RefreshCw,
  RotateCcw,
  Tv,
  X,
} from 'lucide-react'
import {
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  HeaderTab,
  InfiniteScrollSentinel,
  NumberInput,
  ProgressiveGrid,
  QueryErrorState,
  Skeleton,
  Slider,
  cn,
} from '@/design-system'
import { api } from '@/lib/api/client'
import type { SubscribeItem } from '@/lib/api/types'
import { SubscribeFormDialog } from '@/features/subscribe/SubscribeFormDialog'
import { useOpenEditAfterAddSubscribe, useQuickMovieSubscribe } from '@/features/subscribe/subscribePreferences'
import {
  type ExtendedMediaItem,
  MediaCard,
  buildSubscribedMediaKeySet,
  findMatchingSubscribe,
  isMediaInSubscribedSet,
  normalizeMediaTypeText,
  resolveMediaRouteId,
} from './MediaCard'
import { SubscribeSeasonDialog } from './SubscribeSeasonDialog'

type DiscoverSourceKey = 'tmdb' | 'douban' | 'bangumi' | 'anilist' | 'bilibili' | 'tencentvideo' | 'mangguo'
type BangumiMode = 'index' | 'calendar'

const CURRENT_YEAR = new Date().getFullYear()
const TODAY_WEEKDAY = new Date().getDay() || 7

function formatTodayDateStr(): string {
  const d = new Date()
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

const DISCOVER_SOURCE_TABS: Array<{ value: DiscoverSourceKey; label: string }> = [
  { value: 'tmdb', label: 'TheMovieDb' },
  { value: 'douban', label: '豆瓣' },
  { value: 'bangumi', label: 'Bangumi' },
  { value: 'anilist', label: 'AniList' },
  { value: 'bilibili', label: '哔哩哔哩' },
  { value: 'tencentvideo', label: '腾讯视频' },
  { value: 'mangguo', label: '芒果TV' },
]

/* ==================== TMDB 筛选项 ==================== */
const TMDB_MOVIE_SORT_FIELDS = [
  { value: 'popularity', label: '热度' },
  { value: 'primary_release_date', label: '首映时间' },
  { value: 'vote_average', label: '评分' },
]

const TMDB_TV_SORT_FIELDS = [
  { value: 'popularity', label: '热度' },
  { value: 'first_air_date', label: '首播时间' },
  { value: 'vote_average', label: '评分' },
]

const TMDB_MOVIE_GENRE_OPTIONS = [
  { value: '', label: '全部' },
  { value: '28', label: '动作' },
  { value: '12', label: '冒险' },
  { value: '16', label: '动画' },
  { value: '35', label: '喜剧' },
  { value: '80', label: '犯罪' },
  { value: '99', label: '纪录片' },
  { value: '18', label: '剧情' },
  { value: '10751', label: '家庭' },
  { value: '14', label: '奇幻' },
  { value: '36', label: '历史' },
  { value: '27', label: '恐怖' },
  { value: '10402', label: '音乐' },
  { value: '9648', label: '悬疑' },
  { value: '10749', label: '爱情' },
  { value: '878', label: '科幻' },
  { value: '10770', label: '电视电影' },
  { value: '53', label: '惊悚' },
  { value: '10752', label: '战争' },
  { value: '37', label: '西部' },
]

const TMDB_TV_GENRE_OPTIONS = [
  { value: '', label: '全部' },
  { value: '10759', label: '动作冒险' },
  { value: '16', label: '动画' },
  { value: '35', label: '喜剧' },
  { value: '80', label: '犯罪' },
  { value: '99', label: '纪录' },
  { value: '18', label: '剧情' },
  { value: '10751', label: '家庭' },
  { value: '10762', label: '儿童' },
  { value: '9648', label: '悬疑' },
  { value: '10763', label: '新闻' },
  { value: '10764', label: '真人秀' },
  { value: '10765', label: '科幻奇幻' },
  { value: '10766', label: '肥皂剧' },
  { value: '10767', label: '脱口秀' },
  { value: '10768', label: '战争政治' },
  { value: '37', label: '西部' },
]

const TMDB_TV_NETWORK_OPTIONS = [
  { value: '', label: '全部' },
  { value: '213', label: 'Netflix' },
  { value: '2739', label: 'Disney+' },
  { value: '2552', label: 'Apple TV+' },
  { value: '49|3186', label: 'HBO / Max' },
  { value: '1024', label: 'Prime Video' },
  { value: '453', label: 'Hulu' },
  { value: '2007', label: '腾讯视频' },
  { value: '1330', label: '爱奇艺' },
  { value: '1419', label: '优酷' },
  { value: '1631', label: '芒果TV' },
  { value: '1605', label: 'Bilibili' },
  { value: '1366', label: 'CCTV' },
]

const YEAR_DECADE_RANGES: Record<string, { gte: string; lte: string }> = {
  '2020s': { gte: '2020-01-01', lte: '2029-12-31' },
  '2010s': { gte: '2010-01-01', lte: '2019-12-31' },
  '2000s': { gte: '2000-01-01', lte: '2009-12-31' },
  '1990s': { gte: '1990-01-01', lte: '1999-12-31' },
}

const TMDB_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 10 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
  { value: '2020s', label: '2020s' },
  { value: '2010s', label: '2010s' },
  { value: '2000s', label: '2000s' },
  { value: '1990s', label: '1990s' },
]

const TMDB_LANGUAGE_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'zh', label: '华语' },
  { value: 'en', label: '英语' },
  { value: 'ja', label: '日语' },
  { value: 'ko', label: '韩语' },
  { value: 'fr', label: '法语' },
  { value: 'de', label: '德语' },
  { value: 'es', label: '西语' },
  { value: 'it', label: '意语' },
  { value: 'ru', label: '俄语' },
  { value: 'th', label: '泰语' },
]

/* ==================== 豆瓣 6 维筛选项 ==================== */
const DOUBAN_SORT_OPTIONS = [
  { value: 'U', label: '综合排序' },
  { value: 'T', label: '近期热度' },
  { value: 'S', label: '高分优先' },
  { value: 'R', label: '近期上映' },
]

const DOUBAN_GENRE_OPTIONS = [
  { value: '', label: '全部' },
  ...['喜剧', '爱情', '动作', '科幻', '动画', '悬疑', '犯罪', '惊悚', '冒险', '音乐', '历史', '奇幻', '恐怖', '战争', '传记', '歌舞', '武侠', '灾难', '西部', '纪录片', '短片'].map(
    v => ({ value: v, label: v }),
  ),
]

const DOUBAN_ZONE_OPTIONS = [
  { value: '', label: '全部' },
  ...['华语', '欧美', '韩国', '日本', '中国大陆', '美国', '中国香港', '中国台湾', '英国', '法国', '德国', '意大利', '西班牙', '印度', '泰国', '俄罗斯'].map(
    v => ({ value: v, label: v }),
  ),
]

const DOUBAN_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 6 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
  { value: '2020年代', label: '2020年代' },
  { value: '2010年代', label: '2010年代' },
  { value: '2000年代', label: '2000年代' },
  { value: '90年代', label: '90年代' },
  { value: '80年代', label: '80年代' },
  { value: '70年代', label: '70年代' },
  { value: '60年代', label: '60年代' },
]

/* ==================== Bangumi 双模筛选项 ==================== */
const BANGUMI_CAT_OPTIONS = [
  { value: '', label: '全部' },
  { value: '1', label: 'TV' },
  { value: '2', label: 'OVA' },
  { value: '3', label: '剧场版' },
  { value: '5', label: 'WEB' },
  { value: '0', label: '其他' },
]

const BANGUMI_SORT_OPTIONS = [
  { value: 'rank', label: '排名' },
  { value: 'date', label: '日期' },
]

const BANGUMI_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 10 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
]

const BANGUMI_WEEKDAY_OPTIONS = [
  { value: 0, label: '全部' },
  { value: 1, label: '周一' },
  { value: 2, label: '周二' },
  { value: 3, label: '周三' },
  { value: 4, label: '周四' },
  { value: 5, label: '周五' },
  { value: 6, label: '周六' },
  { value: 7, label: '周日' },
]

/* ==================== AniList 7 维筛选项 ==================== */
const ANILIST_SORT_OPTIONS = [
  { value: 'POPULARITY_DESC', label: '人气优先' },
  { value: 'TRENDING_DESC', label: '趋势优先' },
  { value: 'SCORE_DESC', label: '评分优先' },
  { value: 'START_DATE_DESC', label: '最新开播' },
]

const ANILIST_FORMAT_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'TV', label: 'TV' },
  { value: 'TV_SHORT', label: '短番' },
  { value: 'MOVIE', label: '剧场版' },
  { value: 'OVA', label: 'OVA' },
  { value: 'ONA', label: 'ONA' },
  { value: 'SPECIAL', label: '特别篇' },
  { value: 'MUSIC', label: '音乐' },
]

const ANILIST_GENRE_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'Action', label: '动作' },
  { value: 'Adventure', label: '冒险' },
  { value: 'Comedy', label: '喜剧' },
  { value: 'Drama', label: '剧情' },
  { value: 'Fantasy', label: '奇幻' },
  { value: 'Horror', label: '恐怖' },
  { value: 'Mahou Shoujo', label: '魔法少女' },
  { value: 'Mecha', label: '机战' },
  { value: 'Music', label: '音乐' },
  { value: 'Mystery', label: '悬疑' },
  { value: 'Psychological', label: '心理' },
  { value: 'Romance', label: '恋爱' },
  { value: 'Sci-Fi', label: '科幻' },
  { value: 'Slice of Life', label: '日常' },
  { value: 'Sports', label: '运动' },
  { value: 'Supernatural', label: '超自然' },
  { value: 'Thriller', label: '惊悚' },
]

const ANILIST_SEASON_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'WINTER', label: '冬季' },
  { value: 'SPRING', label: '春季' },
  { value: 'SUMMER', label: '夏季' },
  { value: 'FALL', label: '秋季' },
]

const ANILIST_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 15 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
]

const ANILIST_STATUS_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'RELEASING', label: '连载中' },
  { value: 'FINISHED', label: '已完结' },
  { value: 'NOT_YET_RELEASED', label: '未播出' },
]

const ANILIST_COUNTRY_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'JP', label: '日本' },
  { value: 'CN', label: '中国' },
  { value: 'KR', label: '韩国' },
  { value: 'TW', label: '中国台湾' },
]

/* ==================== 哔哩哔哩 筛选项 ==================== */
const BILI_CHANNEL_OPTIONS = [
  { value: 'bangumi', label: '番剧' },
  { value: 'guo', label: '国创' },
  { value: 'tv', label: '电视剧' },
  { value: 'movie', label: '电影' },
  { value: 'documentary', label: '纪录片' },
  { value: 'variety', label: '综艺' },
]

const BILI_ORDER_OPTIONS = [
  { value: '2', label: '播放数量' },
  { value: '3', label: '追番人数' },
  { value: '4', label: '最高评分' },
  { value: '0', label: '更新时间' },
  { value: '5', label: '开播时间' },
]

const BILI_AREA_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  bangumi: [
    { value: '', label: '全部' },
    { value: '2', label: '日本' },
    { value: '3', label: '美国' },
  ],
  tv: [
    { value: '', label: '全部' },
    { value: '1', label: '中国大陆' },
    { value: '6,7', label: '中国港台' },
    { value: '2', label: '日本' },
    { value: '3', label: '美国' },
    { value: '4', label: '英国' },
    { value: '8', label: '韩国' },
    { value: '9', label: '法国' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '1', label: '中国大陆' },
    { value: '6,7', label: '中国港台' },
    { value: '2', label: '日本' },
    { value: '3', label: '美国' },
    { value: '4', label: '英国' },
    { value: '8', label: '韩国' },
    { value: '9', label: '法国' },
  ],
}

const BILI_STYLE_OPTIONS = [
  { value: '', label: '全部' },
  { value: '10010', label: '原创' },
  { value: '10011', label: '漫画改' },
  { value: '10012', label: '小说改' },
  { value: '10016', label: '热血' },
  { value: '10018', label: '奇幻' },
  { value: '10020', label: '战斗' },
  { value: '10021', label: '搞笑' },
  { value: '10022', label: '日常' },
  { value: '10023', label: '科幻' },
  { value: '10027', label: '治愈' },
  { value: '10030', label: '悬疑' },
]

const BILI_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 12 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
]

const BILI_FINISH_OPTIONS = [
  { value: '', label: '全部' },
  { value: '1', label: '完结' },
  { value: '0', label: '连载' },
]

const BILI_SPOKEN_OPTIONS = [
  { value: '', label: '全部' },
  { value: '1', label: '原声' },
  { value: '2', label: '中文配音' },
]

const BILI_COPYRIGHT_OPTIONS = [
  { value: '', label: '全部' },
  { value: '3', label: '独家' },
  { value: '1,2,4', label: '其他' },
]

const BILI_PAY_OPTIONS = [
  { value: '', label: '全部' },
  { value: '1', label: '免费' },
  { value: '4,6', label: '大会员' },
  { value: '2,6', label: '付费' },
]

/* ==================== 腾讯视频 筛选项（不含短剧频道） ==================== */
const TENCENT_CHANNEL_OPTIONS = [
  { value: 'tv', label: '电视剧' },
  { value: 'movie', label: '电影' },
  { value: 'anime', label: '动漫' },
  { value: 'variety', label: '综艺' },
  { value: 'documentary', label: '纪录片' },
  { value: 'children', label: '少儿' },
]

const TENCENT_SORT_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '75', label: '最热' },
    { value: '79', label: '最新' },
    { value: '85', label: '好评' },
  ],
  movie: [
    { value: '75', label: '最热' },
    { value: '83', label: '最新' },
    { value: '81', label: '好评' },
  ],
  anime: [
    { value: '75', label: '最热' },
    { value: '23', label: '最近更新' },
    { value: '85', label: '好评' },
  ],
  variety: [
    { value: '75', label: '最热' },
    { value: '79', label: '最新' },
    { value: '85', label: '好评' },
  ],
  documentary: [
    { value: '75', label: '最热' },
    { value: '79', label: '最新' },
    { value: '85', label: '好评' },
  ],
  children: [
    { value: '75', label: '最热' },
    { value: '79', label: '最新' },
    { value: '85', label: '好评' },
  ],
}

const TENCENT_ITYPE_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: '1', label: '爱情' },
    { value: '2', label: '都市' },
    { value: '3', label: '青春' },
    { value: '4', label: '奇幻' },
    { value: '5', label: '武侠' },
    { value: '6', label: '古装' },
    { value: '7', label: '科幻' },
    { value: '8', label: '猎奇' },
    { value: '9', label: '竞技' },
    { value: '10', label: '传奇' },
    { value: '11', label: '军旅' },
    { value: '12', label: '家庭' },
    { value: '13', label: '喜剧' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '4', label: '动作' },
    { value: '3', label: '喜剧' },
    { value: '5', label: '爱情' },
    { value: '12', label: '科幻' },
    { value: '6', label: '犯罪' },
    { value: '7', label: '冒险' },
    { value: '11', label: '恐怖' },
    { value: '15', label: '动画' },
    { value: '8', label: '战争' },
    { value: '10', label: '悬疑' },
    { value: '25', label: '灾难' },
    { value: '26', label: '青春' },
  ],
  anime: [
    { value: '', label: '全部' },
    { value: '1', label: '搞笑' },
    { value: '2', label: '冒险' },
    { value: '4', label: '科幻' },
    { value: '7', label: '恋爱' },
    { value: '9', label: '玄幻' },
    { value: '13', label: '武侠' },
    { value: '15', label: '日常' },
    { value: '17', label: '悬疑' },
    { value: '21', label: '奇幻' },
    { value: '23', label: '仙侠' },
    { value: '24', label: '都市' },
    { value: '25', label: '治愈' },
  ],
}

const TENCENT_AREA_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: '0', label: '内地' },
    { value: '14', label: '中国香港' },
    { value: '4', label: '中国台湾' },
    { value: '8', label: '美国' },
    { value: '1', label: '英国' },
    { value: '5', label: '韩国' },
    { value: '10', label: '日本' },
    { value: '9', label: '泰国' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '100024', label: '内地' },
    { value: '100025', label: '中国香港' },
    { value: '100026', label: '中国台湾' },
    { value: '100029', label: '美国' },
    { value: '100027', label: '日本' },
    { value: '100028', label: '韩国' },
    { value: '100031', label: '泰国' },
    { value: '15', label: '英国' },
    { value: '16', label: '法国' },
  ],
  anime: [
    { value: '', label: '全部' },
    { value: '1', label: '内地' },
    { value: '2', label: '日本' },
    { value: '3', label: '欧美' },
    { value: '4', label: '其他' },
  ],
}

const TENCENT_TV_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  { value: '2026', label: '2026' },
  { value: '2025', label: '2025' },
  { value: '2', label: '2024' },
  { value: '3', label: '2023' },
  { value: '4', label: '2022' },
  { value: '5', label: '2021' },
  { value: '6', label: '2020-2016' },
  { value: '7', label: '2015-2011' },
  { value: '8', label: '2010-2000' },
]

const RECENT_10_YEAR_OPTIONS = [
  { value: '', label: '全部' },
  ...Array.from({ length: 10 }, (_, i) => {
    const y = String(CURRENT_YEAR - i)
    return { value: y, label: y }
  }),
]

const TENCENT_PAY_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: '1', label: '免费' },
    { value: '2', label: '限免' },
    { value: '3', label: 'VIP' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '1', label: '免费' },
    { value: '8', label: 'VIP' },
    { value: '4', label: '付费' },
  ],
  anime: [
    { value: '', label: '全部' },
    { value: '867', label: '免费' },
    { value: '6', label: 'VIP' },
  ],
}

/* ==================== 芒果TV 筛选项 ==================== */
const MANGGUO_CHANNEL_OPTIONS = [
  { value: 'tv', label: '电视剧' },
  { value: 'variety', label: '综艺' },
  { value: 'movie', label: '电影' },
  { value: 'anime', label: '动漫' },
  { value: 'documentary', label: '纪录片' },
  { value: 'children', label: '少儿' },
]

const MANGGUO_SORT_OPTIONS = [
  { value: 'c2', label: '最热' },
  { value: 'c1', label: '最新' },
]

const MANGGUO_KIND_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: '3094', label: '爱情' },
    { value: '3093', label: '都市' },
    { value: '3003', label: '青春' },
    { value: '3092', label: '奇幻' },
    { value: '148', label: '古装' },
    { value: '3091', label: '军旅' },
    { value: '3090', label: '武侠' },
    { value: '3088', label: '科幻' },
    { value: '3087', label: '竞技' },
  ],
  variety: [
    { value: '', label: '全部' },
    { value: '8', label: '音乐' },
    { value: '3075', label: '推理' },
    { value: '9', label: '生活' },
    { value: '7', label: '情感' },
    { value: '170', label: '旅游' },
    { value: '3143', label: '文化' },
    { value: '3011', label: '美食' },
    { value: '3152', label: '语言' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '175', label: '爱情' },
    { value: '176', label: '喜剧' },
    { value: '177', label: '动作' },
    { value: '178', label: '科幻' },
    { value: '3028', label: '剧情' },
    { value: '3027', label: '奇幻' },
    { value: '39', label: '青春' },
    { value: '3096', label: '国漫' },
    { value: '34', label: '励志' },
  ],
  anime: [
    { value: '', label: '全部' },
    { value: '84', label: '恋爱' },
    { value: '87', label: '冒险' },
    { value: '64', label: '魔法' },
    { value: '63', label: '青春' },
    { value: '62', label: '搞笑' },
    { value: '3150', label: '玄幻' },
    { value: '195', label: '武侠' },
    { value: '90', label: '科幻' },
    { value: '71', label: '经典' },
  ],
}

const MANGGUO_AREA_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: '10', label: '内地' },
    { value: '12', label: '港台' },
    { value: '193', label: '泰国' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: '27', label: '内地' },
    { value: '3036', label: '中国香港' },
    { value: '3073', label: '欧美' },
    { value: 'other', label: '其他' },
  ],
  anime: [
    { value: '', label: '全部' },
    { value: '52', label: '内地' },
    { value: '53', label: '欧美' },
    { value: '55', label: '其他' },
  ],
}

const MANGGUO_PAY_BY_CHANNEL: Record<string, Array<{ value: string; label: string }>> = {
  tv: [
    { value: '', label: '全部' },
    { value: 'b1', label: '免费' },
    { value: 'b2', label: 'VIP' },
  ],
  variety: [
    { value: '', label: '全部' },
    { value: 'b1', label: '免费' },
    { value: 'b2', label: 'VIP' },
  ],
  movie: [
    { value: '', label: '全部' },
    { value: 'b1', label: '免费' },
    { value: 'b2', label: 'VIP' },
    { value: 'b3', label: 'VIP用券' },
    { value: 'b4', label: '付费点播' },
  ],
}

function FilterChip({
  active,
  label,
  badge,
  onClick,
}: {
  active: boolean
  label: string
  badge?: string
  onClick: () => void
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-pressed={active}
      className={cn(
        'mp-touch-target h-[26px] px-2.5 rounded-[6px] border text-xs tabular-nums whitespace-nowrap shrink-0 inline-flex items-center gap-1 transition-colors duration-150 cursor-pointer',
        active
          ? 'border-[var(--tile-selected-border)] bg-[var(--accent-soft)] text-[var(--accent-text)] font-semibold'
          : 'border-[var(--border-hairline)] bg-transparent text-[var(--fg-secondary)] hover:border-[var(--border-strong)] hover:bg-[var(--tile-bg)] hover:text-[var(--fg-primary)] font-normal',
      )}
    >
      <span>{label}</span>
      {badge && (
        <span className="h-[16px] px-1 rounded-[4px] bg-[var(--accent-primary)]/18 text-[var(--accent-text)] mp-text-ui font-semibold leading-none inline-flex items-center">
          {badge}
        </span>
      )}
    </button>
  )
}

function FilterRow({
  label,
  children,
  trailing,
  wrap = true,
  scrollOnMobile = true,
}: {
  label: string
  children: React.ReactNode
  trailing?: React.ReactNode
  wrap?: boolean
  scrollOnMobile?: boolean
}) {
  return (
    <div className="flex items-start gap-2 min-h-[28px] flex-wrap sm:flex-nowrap">
      <span className="w-[44px] shrink-0 text-[12px] font-medium text-[var(--fg-muted)] h-[30px] inline-flex items-center">
        {label}
      </span>
      <div className="relative flex-1 min-w-0">
        <div
          className={cn(
            'flex items-center gap-1 py-0.5',
            !wrap
              ? 'flex-nowrap overflow-x-auto mp-no-scrollbar pr-6'
              : scrollOnMobile
                ? 'flex-nowrap overflow-x-auto sm:flex-wrap sm:overflow-visible mp-no-scrollbar pr-6 sm:pr-0'
                : 'flex-wrap',
          )}
        >
          {children}
        </div>
        {(!wrap || scrollOnMobile) && (
          <div
            aria-hidden="true"
            className={cn(
              'pointer-events-none absolute right-0 top-0 bottom-0 w-7 bg-gradient-to-l from-[var(--bg-canvas)] to-transparent',
              wrap && 'sm:hidden',
            )}
          />
        )}
      </div>
      {trailing && <div className="flex items-center gap-1.5 shrink-0 min-h-[30px]">{trailing}</div>}
    </div>
  )
}

/** 筛选面板：行间距 5px；折叠容器自带顶部间距，收起时不留空白 */
const FILTER_PANEL_CLASS = 'mp-anim-tab-in [&>*+*:not([data-filter-collapse])]:mt-[5px]'

/** 高度过渡折叠容器：grid-rows 0fr↔1fr，内容始终挂载，避免展开/收起时页面跳动 */
function FilterCollapse({ open, id, children }: { open: boolean; id?: string; children: React.ReactNode }) {
  return (
    <div
      id={id}
      data-filter-collapse=""
      aria-hidden={!open}
      inert={!open}
      className={cn(
        'grid transition-[grid-template-rows,opacity] duration-200 ease-linear motion-reduce:transition-none',
        open ? 'grid-rows-[1fr] opacity-100' : 'grid-rows-[0fr] opacity-0',
      )}
    >
      <div className="min-h-0 overflow-hidden">
        <div className="space-y-[5px] pt-[5px]">{children}</div>
      </div>
    </div>
  )
}

type ActiveFilterPill = { key: string; label: string; onRemove: () => void }

function optionLabel(options: Array<{ value: string | number; label: string }>, value: string | number): string {
  return options.find(o => o.value === value)?.label ?? String(value)
}

/** 收起态的已激活筛选摘要：紧贴紧凑顶条下方，逐个 × 移除 */
function ActiveFilterSummary({ pills }: { pills: ActiveFilterPill[] }) {
  return (
    <div className="pt-2 border-t border-[var(--mp-hairline)] flex items-center gap-1.5 flex-wrap">
      <span className="mp-text-ui font-medium text-[var(--fg-muted)] mr-0.5 shrink-0">已选</span>
      {pills.map(p => (
        <span
          key={p.key}
          className="h-[24px] pl-2 pr-0.5 rounded-[6px] border border-[var(--tile-selected-border)] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-medium whitespace-nowrap inline-flex items-center gap-1"
        >
          <span>{p.label}</span>
          <button
            type="button"
            onClick={p.onRemove}
            aria-label={`移除筛选：${p.label}`}
            className="h-5 w-5 mp-touch-target rounded-[4px] inline-flex items-center justify-center hover:bg-[var(--accent-primary)]/18 transition-colors duration-150 cursor-pointer"
          >
            <X className="h-3 w-3" />
          </button>
        </span>
      ))}
    </div>
  )
}

/** 紧凑下拉选择器（用于首屏单行顶条收敛排序与多频道入口） */
function CompactMenuSelect({
  prefix,
  ariaLabel,
  icon,
  value,
  options,
  onChange,
  footer,
}: {
  prefix?: string
  ariaLabel: string
  icon?: React.ReactNode
  value: string
  options: Array<{ value: string; label: string }>
  onChange: (val: string) => void
  footer?: React.ReactNode
}) {
  const currentLabel = options.find(o => o.value === value)?.label ?? options[0]?.label ?? ''
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          aria-label={ariaLabel}
          className="mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] cursor-pointer whitespace-nowrap"
        >
          {icon}
          {prefix && <span className="text-[var(--fg-muted)] font-normal">{prefix}</span>}
          <span>{currentLabel}</span>
          <ChevronDown className="h-3 w-3 text-[var(--fg-muted)] shrink-0" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="min-w-[168px]">
        {options.map(opt => {
          const active = opt.value === value
          return (
            <DropdownMenuItem
              key={opt.value}
              onSelect={() => onChange(opt.value)}
              className="justify-between"
            >
              <span>{opt.label}</span>
              {active && <Check className="h-3.5 w-3.5 text-[var(--accent-text)]" />}
            </DropdownMenuItem>
          )
        })}
        {footer}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

/**
 * 1:1 复刻旧版 MoviePilot-Neo `discover.vue` + 4 大源筛选视图：
 * TMDB（含流媒体平台/包含未上映/剔除短剧/最低评分数）、豆瓣 6 维、Bangumi 双模（索引+每日放送）、AniList 7 维 + 触底无限加载。
 */
export default function DiscoverPage() {
  const [searchParams, setSearchParams] = useSearchParams()
  const initSource = (searchParams.get('source') || 'tmdb') as DiscoverSourceKey
  const initType = searchParams.get('type') === 'tv' ? 'tv' : 'movie'
  const initScore = Number(searchParams.get('score') || 0)
  const initVotes = Number(searchParams.get('votes') || 0)
  const initBgmDayRaw = searchParams.get('bgm_day')
  const initBgmDay = initBgmDayRaw !== null && Number.isFinite(Number(initBgmDayRaw)) ? Number(initBgmDayRaw) : TODAY_WEEKDAY

  const [source, setSource] = useState<DiscoverSourceKey>(
    DISCOVER_SOURCE_TABS.some(t => t.value === initSource) ? initSource : 'tmdb',
  )
  const [filtersExpanded, setFiltersExpanded] = useState<boolean>(false)
  const [excludeShortDrama, setExcludeShortDrama] = useState<boolean>(searchParams.get('short') !== '0')

  // TMDB 筛选状态（与 URL searchParams 同步，进详情返回后不重置）
  const [tmdbType, setTmdbType] = useState<'movie' | 'tv'>(initType)
  const [sortBy, setSortBy] = useState<string>(searchParams.get('sort') || 'popularity.desc')
  const [genre, setGenre] = useState<string>(searchParams.get('genre') || '')
  const [withNetwork, setWithNetwork] = useState<string>(searchParams.get('network') || '')
  const [year, setYear] = useState<string>(searchParams.get('year') || '')
  const [language, setLanguage] = useState<string>(searchParams.get('lang') || '')
  const [minScore, setMinScore] = useState<number>(Number.isFinite(initScore) && initScore > 0 ? initScore : 0)
  const [minVoteCount, setMinVoteCount] = useState<number>(Number.isFinite(initVotes) && initVotes > 0 ? Math.trunc(initVotes) : 0)
  const [includeUpcoming, setIncludeUpcoming] = useState<boolean>(searchParams.get('upcoming') === '1')

  // 豆瓣 6 维状态
  const [doubanType, setDoubanType] = useState<'movies' | 'tvs'>(searchParams.get('db_type') === 'tvs' ? 'tvs' : 'movies')
  const [doubanSort, setDoubanSort] = useState<string>(searchParams.get('db_sort') || 'U')
  const [doubanGenre, setDoubanGenre] = useState<string>(searchParams.get('db_genre') || '')
  const [doubanZone, setDoubanZone] = useState<string>(searchParams.get('db_zone') || '')
  const [doubanYear, setDoubanYear] = useState<string>(searchParams.get('db_year') || '')

  // Bangumi 双模状态
  const [bangumiMode, setBangumiMode] = useState<BangumiMode>(searchParams.get('bgm_mode') === 'calendar' ? 'calendar' : 'index')
  const [bangumiCat, setBangumiCat] = useState<string>(searchParams.get('bgm_cat') || '')
  const [bangumiSort, setBangumiSort] = useState<string>(searchParams.get('bgm_sort') || 'rank')
  const [bangumiYear, setBangumiYear] = useState<string>(searchParams.get('bgm_year') || '')
  const [bangumiWeekday, setBangumiWeekday] = useState<number>(initBgmDay)

  // AniList 7 维状态
  const [anilistSort, setAnilistSort] = useState<string>(searchParams.get('ali_sort') || 'POPULARITY_DESC')
  const [anilistFormat, setAnilistFormat] = useState<string>(searchParams.get('ali_fmt') || '')
  const [anilistGenre, setAnilistGenre] = useState<string>(searchParams.get('ali_genre') || '')
  const [anilistSeason, setAnilistSeason] = useState<string>(searchParams.get('ali_season') || '')
  const [anilistYear, setAnilistYear] = useState<string>(searchParams.get('ali_year') || '')
  const [anilistStatus, setAnilistStatus] = useState<string>(searchParams.get('ali_status') || '')
  const [anilistCountry, setAnilistCountry] = useState<string>(searchParams.get('ali_country') || '')

  // 哔哩哔哩状态
  const [biliChannel, setBiliChannel] = useState<string>(searchParams.get('bili_ch') || 'bangumi')
  const [biliOrder, setBiliOrder] = useState<string>(searchParams.get('bili_ord') || '2')
  const [biliArea, setBiliArea] = useState<string>(searchParams.get('bili_area') || '')
  const [biliStyle, setBiliStyle] = useState<string>(searchParams.get('bili_style') || '')
  const [biliYear, setBiliYear] = useState<string>(searchParams.get('bili_year') || '')
  const [biliFinish, setBiliFinish] = useState<string>(searchParams.get('bili_fin') || '')
  const [biliSpoken, setBiliSpoken] = useState<string>(searchParams.get('bili_spk') || '')
  const [biliCopyright, setBiliCopyright] = useState<string>(searchParams.get('bili_cp') || '')
  const [biliPay, setBiliPay] = useState<string>(searchParams.get('bili_pay') || '')

  // 腾讯视频状态
  const [txChannel, setTxChannel] = useState<string>(searchParams.get('tx_ch') || 'tv')
  const [txSort, setTxSort] = useState<string>(searchParams.get('tx_sort') || '75')
  const [txItype, setTxItype] = useState<string>(searchParams.get('tx_type') || '')
  const [txArea, setTxArea] = useState<string>(searchParams.get('tx_area') || '')
  const [txYear, setTxYear] = useState<string>(searchParams.get('tx_year') || '')
  const [txPay, setTxPay] = useState<string>(searchParams.get('tx_pay') || '')

  // 芒果TV状态
  const [mgChannel, setMgChannel] = useState<string>(searchParams.get('mg_ch') || 'tv')
  const [mgSort, setMgSort] = useState<string>(searchParams.get('mg_sort') || 'c2')
  const [mgKind, setMgKind] = useState<string>(searchParams.get('mg_kind') || '')
  const [mgArea, setMgArea] = useState<string>(searchParams.get('mg_area') || '')
  const [mgYear, setMgYear] = useState<string>(searchParams.get('mg_year') || '')
  const [mgPay, setMgPay] = useState<string>(searchParams.get('mg_pay') || '')

  // 将当前非默认筛选条件持久化至 URL searchParams，确保进入详情页后退回不丢失筛选
  useEffect(() => {
    const next = new URLSearchParams()
    if (source !== 'tmdb') next.set('source', source)
    if (!excludeShortDrama) next.set('short', '0')
    if (source === 'tmdb') {
      if (tmdbType !== 'movie') next.set('type', tmdbType)
      if (sortBy !== 'popularity.desc') next.set('sort', sortBy)
      if (genre) next.set('genre', genre)
      if (tmdbType === 'tv' && withNetwork) next.set('network', withNetwork)
      if (year) next.set('year', year)
      if (language) next.set('lang', language)
      if (minScore > 0) next.set('score', String(minScore))
      if (minVoteCount > 0) next.set('votes', String(minVoteCount))
      if (includeUpcoming) next.set('upcoming', '1')
    } else if (source === 'douban') {
      if (doubanType !== 'movies') next.set('db_type', doubanType)
      if (doubanSort !== 'U') next.set('db_sort', doubanSort)
      if (doubanGenre) next.set('db_genre', doubanGenre)
      if (doubanZone) next.set('db_zone', doubanZone)
      if (doubanYear) next.set('db_year', doubanYear)
    } else if (source === 'bangumi') {
      if (bangumiMode !== 'index') next.set('bgm_mode', bangumiMode)
      if (bangumiMode === 'calendar') {
        if (bangumiWeekday !== TODAY_WEEKDAY) next.set('bgm_day', String(bangumiWeekday))
      } else {
        if (bangumiCat) next.set('bgm_cat', bangumiCat)
        if (bangumiSort !== 'rank') next.set('bgm_sort', bangumiSort)
        if (bangumiYear) next.set('bgm_year', bangumiYear)
      }
    } else if (source === 'anilist') {
      if (anilistSort !== 'POPULARITY_DESC') next.set('ali_sort', anilistSort)
      if (anilistFormat) next.set('ali_fmt', anilistFormat)
      if (anilistGenre) next.set('ali_genre', anilistGenre)
      if (anilistSeason) next.set('ali_season', anilistSeason)
      if (anilistYear) next.set('ali_year', anilistYear)
      if (anilistStatus) next.set('ali_status', anilistStatus)
      if (anilistCountry) next.set('ali_country', anilistCountry)
    } else if (source === 'bilibili') {
      if (biliChannel !== 'bangumi') next.set('bili_ch', biliChannel)
      if (biliOrder !== '2') next.set('bili_ord', biliOrder)
      if (biliArea) next.set('bili_area', biliArea)
      if (biliStyle) next.set('bili_style', biliStyle)
      if (biliYear) next.set('bili_year', biliYear)
      if (biliFinish) next.set('bili_fin', biliFinish)
      if (biliSpoken) next.set('bili_spk', biliSpoken)
      if (biliCopyright) next.set('bili_cp', biliCopyright)
      if (biliPay) next.set('bili_pay', biliPay)
    } else if (source === 'tencentvideo') {
      if (txChannel !== 'tv') next.set('tx_ch', txChannel)
      if (txSort !== '75') next.set('tx_sort', txSort)
      if (txItype) next.set('tx_type', txItype)
      if (txArea) next.set('tx_area', txArea)
      if (txYear) next.set('tx_year', txYear)
      if (txPay) next.set('tx_pay', txPay)
    } else if (source === 'mangguo') {
      if (mgChannel !== 'tv') next.set('mg_ch', mgChannel)
      if (mgSort !== 'c2') next.set('mg_sort', mgSort)
      if (mgKind) next.set('mg_kind', mgKind)
      if (mgArea) next.set('mg_area', mgArea)
      if (mgYear) next.set('mg_year', mgYear)
      if (mgPay) next.set('mg_pay', mgPay)
    }
    const nextStr = next.toString()
    if (nextStr !== searchParams.toString()) {
      setSearchParams(next, { replace: true })
    }
  }, [
    source,
    excludeShortDrama,
    tmdbType,
    sortBy,
    genre,
    withNetwork,
    year,
    language,
    minScore,
    minVoteCount,
    includeUpcoming,
    doubanType,
    doubanSort,
    doubanGenre,
    doubanZone,
    doubanYear,
    bangumiMode,
    bangumiCat,
    bangumiSort,
    bangumiYear,
    bangumiWeekday,
    anilistSort,
    anilistFormat,
    anilistGenre,
    anilistSeason,
    anilistYear,
    anilistStatus,
    anilistCountry,
    biliChannel,
    biliOrder,
    biliArea,
    biliStyle,
    biliYear,
    biliFinish,
    biliSpoken,
    biliCopyright,
    biliPay,
    txChannel,
    txSort,
    txItype,
    txArea,
    txYear,
    txPay,
    mgChannel,
    mgSort,
    mgKind,
    mgArea,
    mgYear,
    mgPay,
    searchParams,
    setSearchParams,
  ])

  const [subTarget, setSubTarget] = useState<ExtendedMediaItem | null>(null)
  const { openEditAfterAdd } = useOpenEditAfterAddSubscribe()
  const { quickSubscribeMovie } = useQuickMovieSubscribe()
  const [editingSub, setEditingSub] = useState<SubscribeItem | null>(null)
  const [seasonSubTarget, setSeasonSubTarget] = useState<ExtendedMediaItem | null>(null)

  const sortFields = tmdbType === 'tv' ? TMDB_TV_SORT_FIELDS : TMDB_MOVIE_SORT_FIELDS
  const [sortField, sortDirRaw] = sortBy.split('.')
  const sortDir: 'desc' | 'asc' = sortDirRaw === 'asc' ? 'asc' : 'desc'
  const genreOptions = tmdbType === 'tv' ? TMDB_TV_GENRE_OPTIONS : TMDB_MOVIE_GENRE_OPTIONS
  const isTmdbDateDesc = sortBy === 'primary_release_date.desc' || sortBy === 'first_air_date.desc'

  const handleTmdbSortFieldChange = (field: string) => {
    if (field === sortField) return
    setSortBy(`${field}.desc`)
  }

  const handleTmdbTypeChange = (nextType: 'movie' | 'tv') => {
    if (nextType === tmdbType) return
    setTmdbType(nextType)
    setSortBy(prev => {
      if (nextType === 'tv' && prev === 'primary_release_date.desc') return 'first_air_date.desc'
      if (nextType === 'tv' && prev === 'primary_release_date.asc') return 'first_air_date.asc'
      if (nextType === 'movie' && prev === 'first_air_date.desc') return 'primary_release_date.desc'
      if (nextType === 'movie' && prev === 'first_air_date.asc') return 'primary_release_date.asc'
      return prev
    })
    const nextGenres = nextType === 'tv' ? TMDB_TV_GENRE_OPTIONS : TMDB_MOVIE_GENRE_OPTIONS
    if (genre && !nextGenres.some(g => g.value === genre)) {
      setGenre('')
    }
    if (nextType === 'movie' && withNetwork) {
      setWithNetwork('')
    }
  }

  const handleCardSubscribe = (media: ExtendedMediaItem) => {
    const matched = findMatchingSubscribe(media, subscribesQ.data)
    if (matched) {
      setSubTarget(null)
      setEditingSub(matched)
    } else if (normalizeMediaTypeText(media.type) === '电视剧') {
      setSeasonSubTarget({ ...media, type: '电视剧' })
    } else if (openEditAfterAdd) {
      setEditingSub(null)
      setSubTarget(media)
    } else {
      void quickSubscribeMovie(media)
    }
  }

  const subscribesQ = useQuery({
    queryKey: ['subscribe', 'list', 'for-cards'],
    queryFn: async () => {
      const res = await api.get<SubscribeItem[]>('subscribe/')
      return Array.isArray(res) ? res : []
    },
    staleTime: 60_000,
    retry: false,
  })

  const subscribedKeys = useMemo(() => buildSubscribedMediaKeySet(subscribesQ.data), [subscribesQ.data])

  const handleBiliChannelChange = (ch: string) => {
    if (ch === biliChannel) return
    setBiliChannel(ch)
    setBiliArea('')
    setBiliStyle('')
    setBiliFinish('')
    setBiliSpoken('')
    setBiliCopyright('')
  }

  const handleTxChannelChange = (ch: string) => {
    if (ch === txChannel) return
    setTxChannel(ch)
    const nextSorts = TENCENT_SORT_BY_CHANNEL[ch] || TENCENT_SORT_BY_CHANNEL.tv
    if (!nextSorts.some(s => s.value === txSort)) {
      setTxSort('75')
    }
    setTxItype('')
    setTxArea('')
    setTxYear('')
    setTxPay('')
  }

  const handleMgChannelChange = (ch: string) => {
    if (ch === mgChannel) return
    setMgChannel(ch)
    setMgKind('')
    setMgArea('')
    setMgYear('')
    setMgPay('')
  }

  const endpointInfo = useMemo(() => {
    if (source === 'tmdb') {
      return {
        endpoint: tmdbType === 'tv' ? 'discover/tmdb_tvs' : 'discover/tmdb_movies',
        fallbackType: tmdbType === 'tv' ? '电视剧' : '电影',
      }
    }
    if (source === 'douban') {
      return {
        endpoint: doubanType === 'tvs' ? 'discover/douban_tvs' : 'discover/douban_movies',
        fallbackType: doubanType === 'tvs' ? '电视剧' : '电影',
      }
    }
    if (source === 'bangumi') {
      return {
        endpoint: bangumiMode === 'calendar' ? 'discover/bangumi_calendar' : 'discover/bangumi',
        fallbackType: '电视剧',
      }
    }
    if (source === 'bilibili') {
      return {
        endpoint: 'discover/bilibili',
        fallbackType: biliChannel === 'movie' ? '电影' : '电视剧',
      }
    }
    if (source === 'tencentvideo') {
      return {
        endpoint: 'discover/tencentvideo',
        fallbackType: txChannel === 'movie' ? '电影' : '电视剧',
      }
    }
    if (source === 'mangguo') {
      return {
        endpoint: 'discover/mangguo',
        fallbackType: mgChannel === 'movie' ? '电影' : '电视剧',
      }
    }
    return { endpoint: 'discover/anilist', fallbackType: '电视剧' }
  }, [source, tmdbType, doubanType, bangumiMode, biliChannel, txChannel, mgChannel])

  const filterKey = [
    source,
    source === 'tmdb'
      ? `${tmdbType}:${sortBy}:${genre}:${withNetwork}:${year}:${language}:${minScore}:${minVoteCount}:${includeUpcoming}:${excludeShortDrama}`
      : source === 'douban'
        ? `${doubanType}:${doubanSort}:${doubanGenre}:${doubanZone}:${doubanYear}:${excludeShortDrama}`
        : source === 'bangumi'
          ? `${bangumiMode}:${bangumiCat}:${bangumiSort}:${bangumiYear}:${bangumiWeekday}`
          : source === 'bilibili'
            ? `${biliChannel}:${biliOrder}:${biliArea}:${biliStyle}:${biliYear}:${biliFinish}:${biliSpoken}:${biliCopyright}:${biliPay}:${excludeShortDrama}`
            : source === 'tencentvideo'
              ? `${txChannel}:${txSort}:${txItype}:${txArea}:${txYear}:${txPay}:${excludeShortDrama}`
              : source === 'mangguo'
                ? `${mgChannel}:${mgSort}:${mgKind}:${mgArea}:${mgYear}:${mgPay}:${excludeShortDrama}`
                : `${anilistSort}:${anilistFormat}:${anilistGenre}:${anilistSeason}:${anilistYear}:${anilistStatus}:${anilistCountry}`,
  ].join('|')

  const isCalendarMode = source === 'bangumi' && bangumiMode === 'calendar'

  const listQuery = useInfiniteQuery({
    queryKey: ['discover', 'list', filterKey],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const pageNum = typeof pageParam === 'number' ? pageParam : 1
      const params: Record<string, string | number | boolean | undefined> = { page: pageNum }
      if (source === 'tmdb') {
        const mappedSort =
          tmdbType === 'tv' && sortBy.startsWith('primary_release_date.')
            ? sortBy.replace('primary_release_date.', 'first_air_date.')
            : tmdbType === 'movie' && sortBy.startsWith('first_air_date.')
              ? sortBy.replace('first_air_date.', 'primary_release_date.')
              : sortBy
        params.sort_by = mappedSort
        if (genre) params.with_genres = genre
        if (tmdbType === 'tv' && withNetwork) params.with_networks = withNetwork
        if (year) {
          const decade = YEAR_DECADE_RANGES[year]
          if (decade) {
            params.date_gte = decade.gte
            params.date_lte =
              isTmdbDateDesc && !includeUpcoming && decade.lte > formatTodayDateStr()
                ? formatTodayDateStr()
                : decade.lte
          } else {
            params.year = year
          }
        } else if (isTmdbDateDesc && !includeUpcoming) {
          params.date_lte = formatTodayDateStr()
        }
        if (language) params.with_original_language = language
        if (minScore > 0) params['vote_average.gte'] = minScore
        if (minVoteCount > 0) {
          params['vote_count.gte'] = minVoteCount
          params.vote_count = minVoteCount
        }
        if (tmdbType === 'tv' && excludeShortDrama) {
          params.exclude_short_drama = true
        }
      } else if (source === 'douban') {
        params.sort = doubanSort
        const tags = [doubanGenre, doubanZone, doubanYear].filter(Boolean).join(',')
        if (tags) params.tags = tags
        if (excludeShortDrama) params.exclude_short_drama = true
      } else if (source === 'bangumi') {
        if (bangumiMode === 'calendar') {
          params.weekday = bangumiWeekday
        } else {
          params.type = 2
          params.sort = bangumiSort
          if (bangumiCat) params.cat = bangumiCat
          if (bangumiYear) params.year = bangumiYear
        }
      } else if (source === 'anilist') {
        params.sort_by = anilistSort
        if (anilistFormat) params.format = anilistFormat
        if (anilistGenre) params.with_genres = anilistGenre
        if (anilistSeason) params.season = anilistSeason
        if (anilistYear) params.year = anilistYear
        if (anilistStatus) params.status = anilistStatus
        if (anilistCountry) params.country = anilistCountry
      } else if (source === 'bilibili') {
        params.mtype = biliChannel
        params.order = biliOrder
        if (biliArea) params.area = biliArea
        if (biliStyle) params.style_id = biliStyle
        if (biliYear) params.year = biliYear
        if (biliFinish) params.is_finish = biliFinish
        if (biliSpoken) params.spoken_language_type = biliSpoken
        if (biliCopyright) params.copyright = biliCopyright
        if (biliPay) params.season_status = biliPay
        params.exclude_short_drama = excludeShortDrama
      } else if (source === 'tencentvideo') {
        params.mtype = txChannel
        params.sort = txSort
        if (txItype) params.itype = txItype
        if (txArea) params.iarea = txArea
        if (txYear) params.iyear = txYear
        if (txPay) params.ipay = txPay
        params.exclude_short_drama = excludeShortDrama
      } else if (source === 'mangguo') {
        params.mtype = mgChannel
        params.sort = mgSort
        if (mgKind) params.kind = mgKind
        if (mgArea) params.area = mgArea
        if (mgYear) params.year = mgYear
        if (mgPay) params.chargeInfo = mgPay
        params.exclude_short_drama = excludeShortDrama
      }

      const res = await api.get<ExtendedMediaItem[] | { data?: ExtendedMediaItem[] }>(endpointInfo.endpoint, params)
      return Array.isArray(res) ? res : res?.data || []
    },
    getNextPageParam: (lastPage, allPages) => {
      if (isCalendarMode) return undefined
      if (!Array.isArray(lastPage) || lastPage.length < 10) return undefined
      // 若本页所有条目均与已展示条目重复，自动停止避免无意义空翻页
      if (allPages.length >= 2) {
        const prevIds = new Set<string>()
        for (let i = 0; i < allPages.length - 1; i++) {
          for (const it of allPages[i]) prevIds.add(resolveMediaRouteId(it, source))
        }
        const hasFresh = lastPage.some(it => !prevIds.has(resolveMediaRouteId(it, source)))
        if (!hasFresh) return undefined
      }
      return allPages.length + 1
    },
    staleTime: 60_000,
  })

  const accumulated = useMemo(() => {
    const pages = listQuery.data?.pages || []
    const seen = new Set<string>()
    const merged: ExtendedMediaItem[] = []
    for (const p of pages) {
      if (!Array.isArray(p)) continue
      for (const it of p) {
        const k = resolveMediaRouteId(it, source)
        if (!seen.has(k)) {
          seen.add(k)
          merged.push(it)
        }
      }
    }
    return merged
  }, [listQuery.data, source])

  const visibleItems = useMemo(() => {
    let list = accumulated
    if (source === 'tmdb' && minScore > 0) {
      list = list.filter(it => (it.vote_average || 0) >= minScore)
    }
    if (source === 'bangumi' && bangumiMode === 'calendar' && bangumiWeekday > 0) {
      const hasWeekdayField = list.some(
        it => typeof (it as Record<string, unknown>).weekday === 'number' || typeof (it as Record<string, unknown>).air_weekday === 'number',
      )
      if (hasWeekdayField) {
        list = list.filter(it => {
          const rec = it as Record<string, unknown>
          const w = Number(rec.weekday ?? rec.air_weekday ?? 0)
          return w === bangumiWeekday
        })
      }
    }
    return list
  }, [accumulated, source, minScore, bangumiMode, bangumiWeekday])

  const activeFilterCount = useMemo(() => {
    let count = 0
    if (source === 'tmdb') {
      if (sortBy !== 'popularity.desc') count += 1
      if (genre) count += 1
      if (tmdbType === 'tv' && withNetwork) count += 1
      if (year) count += 1
      if (language) count += 1
      if (minScore > 0) count += 1
      if (minVoteCount > 0) count += 1
      if (isTmdbDateDesc && includeUpcoming) count += 1
    } else if (source === 'douban') {
      if (doubanSort !== 'U') count += 1
      if (doubanGenre) count += 1
      if (doubanZone) count += 1
      if (doubanYear) count += 1
    } else if (source === 'bangumi') {
      if (bangumiMode === 'calendar') {
        if (bangumiWeekday !== TODAY_WEEKDAY) count += 1
      } else {
        if (bangumiCat) count += 1
        if (bangumiSort !== 'rank') count += 1
        if (bangumiYear) count += 1
      }
    } else if (source === 'anilist') {
      if (anilistSort !== 'POPULARITY_DESC') count += 1
      if (anilistFormat) count += 1
      if (anilistGenre) count += 1
      if (anilistSeason) count += 1
      if (anilistYear) count += 1
      if (anilistStatus) count += 1
      if (anilistCountry) count += 1
    } else if (source === 'bilibili') {
      if (biliOrder !== '2') count += 1
      if (biliArea) count += 1
      if (biliStyle) count += 1
      if (biliYear) count += 1
      if (biliFinish) count += 1
      if (biliSpoken) count += 1
      if (biliCopyright) count += 1
      if (biliPay) count += 1
    } else if (source === 'tencentvideo') {
      if (txSort !== '75') count += 1
      if (txItype) count += 1
      if (txArea) count += 1
      if (txYear) count += 1
      if (txPay) count += 1
    } else if (source === 'mangguo') {
      if (mgSort !== 'c2') count += 1
      if (mgKind) count += 1
      if (mgArea) count += 1
      if (mgYear) count += 1
      if (mgPay) count += 1
    }
    return count
  }, [
    source,
    sortBy,
    genre,
    tmdbType,
    withNetwork,
    year,
    language,
    minScore,
    minVoteCount,
    isTmdbDateDesc,
    includeUpcoming,
    doubanSort,
    doubanGenre,
    doubanZone,
    doubanYear,
    bangumiMode,
    bangumiCat,
    bangumiSort,
    bangumiYear,
    bangumiWeekday,
    anilistSort,
    anilistFormat,
    anilistGenre,
    anilistSeason,
    anilistYear,
    anilistStatus,
    anilistCountry,
    biliOrder,
    biliArea,
    biliStyle,
    biliYear,
    biliFinish,
    biliSpoken,
    biliCopyright,
    biliPay,
    txSort,
    txItype,
    txArea,
    txYear,
    txPay,
    mgSort,
    mgKind,
    mgArea,
    mgYear,
    mgPay,
  ])

  const resetFilters = () => {
    if (source === 'tmdb') {
      setSortBy('popularity.desc')
      setGenre('')
      setWithNetwork('')
      setYear('')
      setLanguage('')
      setMinScore(0)
      setMinVoteCount(0)
      setIncludeUpcoming(false)
    } else if (source === 'douban') {
      setDoubanSort('U')
      setDoubanGenre('')
      setDoubanZone('')
      setDoubanYear('')
    } else if (source === 'bangumi') {
      if (bangumiMode === 'calendar') {
        setBangumiWeekday(TODAY_WEEKDAY)
      } else {
        setBangumiCat('')
        setBangumiSort('rank')
        setBangumiYear('')
      }
    } else if (source === 'bilibili') {
      setBiliOrder('2')
      setBiliArea('')
      setBiliStyle('')
      setBiliYear('')
      setBiliFinish('')
      setBiliSpoken('')
      setBiliCopyright('')
      setBiliPay('')
    } else if (source === 'tencentvideo') {
      setTxSort('75')
      setTxItype('')
      setTxArea('')
      setTxYear('')
      setTxPay('')
    } else if (source === 'mangguo') {
      setMgSort('c2')
      setMgKind('')
      setMgArea('')
      setMgYear('')
      setMgPay('')
    } else {
      setAnilistSort('POPULARITY_DESC')
      setAnilistFormat('')
      setAnilistGenre('')
      setAnilistSeason('')
      setAnilistYear('')
      setAnilistStatus('')
      setAnilistCountry('')
    }
  }

  const handleSourceChange = (next: string) => {
    const val = next as DiscoverSourceKey
    setSource(val)
  }

  // 折叠区内已激活的筛选（收起时以摘要胶囊展示，可逐个移除）
  const collapsedPills: ActiveFilterPill[] = []
  if (source === 'tmdb') {
    if (genre) collapsedPills.push({ key: 'genre', label: `风格：${optionLabel(genreOptions, genre)}`, onRemove: () => setGenre('') })
    if (tmdbType === 'tv' && withNetwork) {
      collapsedPills.push({
        key: 'network',
        label: `平台：${optionLabel(TMDB_TV_NETWORK_OPTIONS, withNetwork)}`,
        onRemove: () => setWithNetwork(''),
      })
    }
    if (year) collapsedPills.push({ key: 'year', label: `年份：${optionLabel(TMDB_YEAR_OPTIONS, year)}`, onRemove: () => setYear('') })
    if (language) {
      collapsedPills.push({
        key: 'language',
        label: `语言：${optionLabel(TMDB_LANGUAGE_OPTIONS, language)}`,
        onRemove: () => setLanguage(''),
      })
    }
    if (minScore > 0) {
      collapsedPills.push({ key: 'minScore', label: `评分 ≥ ${minScore.toFixed(1)}`, onRemove: () => setMinScore(0) })
    }
    if (minVoteCount > 0) {
      collapsedPills.push({ key: 'minVoteCount', label: `${minVoteCount} 人起评`, onRemove: () => setMinVoteCount(0) })
    }
  } else if (source === 'douban') {
    if (doubanGenre) collapsedPills.push({ key: 'genre', label: `风格：${doubanGenre}`, onRemove: () => setDoubanGenre('') })
    if (doubanZone) collapsedPills.push({ key: 'zone', label: `地区：${doubanZone}`, onRemove: () => setDoubanZone('') })
    if (doubanYear) collapsedPills.push({ key: 'year', label: `年代：${doubanYear}`, onRemove: () => setDoubanYear('') })
  } else if (source === 'bangumi') {
    if (bangumiMode === 'index') {
      if (bangumiCat) {
        collapsedPills.push({
          key: 'cat',
          label: `分类：${optionLabel(BANGUMI_CAT_OPTIONS, bangumiCat)}`,
          onRemove: () => setBangumiCat(''),
        })
      }
      if (bangumiYear) {
        collapsedPills.push({ key: 'year', label: `年份：${bangumiYear}`, onRemove: () => setBangumiYear('') })
      }
    }
  } else if (source === 'anilist') {
    if (anilistFormat) {
      collapsedPills.push({
        key: 'format',
        label: `格式：${optionLabel(ANILIST_FORMAT_OPTIONS, anilistFormat)}`,
        onRemove: () => setAnilistFormat(''),
      })
    }
    if (anilistGenre) {
      collapsedPills.push({
        key: 'genre',
        label: `风格：${optionLabel(ANILIST_GENRE_OPTIONS, anilistGenre)}`,
        onRemove: () => setAnilistGenre(''),
      })
    }
    if (anilistSeason) {
      collapsedPills.push({
        key: 'season',
        label: `季度：${optionLabel(ANILIST_SEASON_OPTIONS, anilistSeason)}`,
        onRemove: () => setAnilistSeason(''),
      })
    }
    if (anilistYear) collapsedPills.push({ key: 'year', label: `年份：${anilistYear}`, onRemove: () => setAnilistYear('') })
    if (anilistStatus) {
      collapsedPills.push({
        key: 'status',
        label: `状态：${optionLabel(ANILIST_STATUS_OPTIONS, anilistStatus)}`,
        onRemove: () => setAnilistStatus(''),
      })
    }
    if (anilistCountry) {
      collapsedPills.push({
        key: 'country',
        label: `国家：${optionLabel(ANILIST_COUNTRY_OPTIONS, anilistCountry)}`,
        onRemove: () => setAnilistCountry(''),
      })
    }
  } else if (source === 'bilibili') {
    const biliAreas = BILI_AREA_BY_CHANNEL[biliChannel]
    if (biliArea && biliAreas) {
      collapsedPills.push({ key: 'area', label: `地区：${optionLabel(biliAreas, biliArea)}`, onRemove: () => setBiliArea('') })
    }
    if (biliStyle) collapsedPills.push({ key: 'style', label: `风格：${optionLabel(BILI_STYLE_OPTIONS, biliStyle)}`, onRemove: () => setBiliStyle('') })
    if (biliYear) collapsedPills.push({ key: 'year', label: `年份：${biliYear}`, onRemove: () => setBiliYear('') })
    if (biliFinish) collapsedPills.push({ key: 'finish', label: `状态：${optionLabel(BILI_FINISH_OPTIONS, biliFinish)}`, onRemove: () => setBiliFinish('') })
    if (biliSpoken) collapsedPills.push({ key: 'spoken', label: `配音：${optionLabel(BILI_SPOKEN_OPTIONS, biliSpoken)}`, onRemove: () => setBiliSpoken('') })
    if (biliCopyright) collapsedPills.push({ key: 'cp', label: `版权：${optionLabel(BILI_COPYRIGHT_OPTIONS, biliCopyright)}`, onRemove: () => setBiliCopyright('') })
    if (biliPay) collapsedPills.push({ key: 'pay', label: `付费：${optionLabel(BILI_PAY_OPTIONS, biliPay)}`, onRemove: () => setBiliPay('') })
  } else if (source === 'tencentvideo') {
    const txItypes = TENCENT_ITYPE_BY_CHANNEL[txChannel]
    const txAreas = TENCENT_AREA_BY_CHANNEL[txChannel]
    const txYears = txChannel === 'tv' ? TENCENT_TV_YEAR_OPTIONS : RECENT_10_YEAR_OPTIONS
    const txPays = TENCENT_PAY_BY_CHANNEL[txChannel]
    if (txItype && txItypes) collapsedPills.push({ key: 'itype', label: `类型：${optionLabel(txItypes, txItype)}`, onRemove: () => setTxItype('') })
    if (txArea && txAreas) collapsedPills.push({ key: 'iarea', label: `地区：${optionLabel(txAreas, txArea)}`, onRemove: () => setTxArea('') })
    if (txYear) collapsedPills.push({ key: 'iyear', label: `年份：${optionLabel(txYears, txYear)}`, onRemove: () => setTxYear('') })
    if (txPay && txPays) collapsedPills.push({ key: 'ipay', label: `资费：${optionLabel(txPays, txPay)}`, onRemove: () => setTxPay('') })
  } else if (source === 'mangguo') {
    const mgKinds = MANGGUO_KIND_BY_CHANNEL[mgChannel]
    const mgAreas = MANGGUO_AREA_BY_CHANNEL[mgChannel]
    const mgPays = MANGGUO_PAY_BY_CHANNEL[mgChannel]
    if (mgKind && mgKinds) collapsedPills.push({ key: 'kind', label: `类型：${optionLabel(mgKinds, mgKind)}`, onRemove: () => setMgKind('') })
    if (mgArea && mgAreas) collapsedPills.push({ key: 'area', label: `地区：${optionLabel(mgAreas, mgArea)}`, onRemove: () => setMgArea('') })
    if (mgYear) collapsedPills.push({ key: 'year', label: `年份：${mgYear}`, onRemove: () => setMgYear('') })
    if (mgPay && mgPays) collapsedPills.push({ key: 'pay', label: `付费：${optionLabel(mgPays, mgPay)}`, onRemove: () => setMgPay('') })
  }
  const collapsedCount = collapsedPills.length
  const filterPanelId = `discover-filters-${source}`

  /** 折叠区尾部：展开时为完整筛选行；收起时为已激活摘要，两者同步高度过渡 */
  const renderCollapsible = (rows: React.ReactNode) => (
    <>
      <FilterCollapse open={filtersExpanded} id={filterPanelId}>
        <div className="pt-2 border-t border-[var(--mp-hairline)] space-y-1.5">{rows}</div>
      </FilterCollapse>
      <FilterCollapse open={!filtersExpanded && collapsedCount > 0}>
        <ActiveFilterSummary pills={collapsedPills} />
      </FilterCollapse>
    </>
  )

  const loadedPageCount = listQuery.data?.pages.length || 1
  const hasMore = Boolean(listQuery.hasNextPage)

  const renderToolbarTrailing = (showShortDramaToggle: boolean, canCollapse = true) => (
    <div className="flex items-center gap-1.5 flex-wrap shrink-0">
      {showShortDramaToggle && (
        <button
          type="button"
          aria-pressed={excludeShortDrama}
          onClick={() => setExcludeShortDrama(v => !v)}
          className={cn(
            'mp-touch-target h-[28px] px-2.5 rounded-[7px] border inline-flex items-center gap-1 text-xs transition-colors duration-150 cursor-pointer whitespace-nowrap',
            excludeShortDrama
              ? 'border-[var(--tile-selected-border)] bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
              : 'mp-tile border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
          )}
        >
          <Filter className="h-3 w-3" />
          <span>剔除短剧</span>
        </button>
      )}
      {activeFilterCount > 0 && (
        <button
          type="button"
          onClick={resetFilters}
          className="mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1 text-xs text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] transition-colors duration-150 cursor-pointer whitespace-nowrap"
        >
          <RotateCcw className="h-3 w-3" />
          <span>重置</span>
          <span className="h-[16px] min-w-[16px] px-1 rounded-[5px] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-semibold tabular-nums inline-flex items-center justify-center">
            {activeFilterCount}
          </span>
        </button>
      )}
      {canCollapse && (
        <button
          type="button"
          aria-expanded={filtersExpanded}
          aria-controls={filterPanelId}
          onClick={() => setFiltersExpanded(v => !v)}
          className={cn(
            'mp-touch-target h-[28px] px-2.5 rounded-[7px] border inline-flex items-center gap-1.5 text-xs transition-colors duration-150 cursor-pointer whitespace-nowrap',
            filtersExpanded || collapsedCount > 0
              ? 'border-[var(--tile-selected-border)] bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
              : 'mp-tile border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
          )}
        >
          <Filter className="h-3 w-3" />
          <span className="tabular-nums">{collapsedCount > 0 ? `筛选 (${collapsedCount})` : '筛选'}</span>
          <ChevronDown
            className={cn(
              'h-3.5 w-3.5 transition-transform duration-200 ease-linear motion-reduce:transition-none',
              filtersExpanded && 'rotate-180',
            )}
          />
        </button>
      )}
    </div>
  )

  return (
    <div className="space-y-4">
      <h1 className="sr-only">探索发现</h1>
      {/* 顶栏动态 Source HeaderTab */}
      <HeaderTab heading={false} items={DISCOVER_SOURCE_TABS} value={source} onChange={handleSourceChange} />

      {/* 1. TMDB 紧凑单行顶条 + 可折叠高维筛选 */}
      {source === 'tmdb' && (
        <div key="discover-tmdb" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <div className="mp-tab-groove inline-flex items-center gap-0.5 p-[2px]">
                <button
                  type="button"
                  aria-pressed={tmdbType === 'movie'}
                  onClick={() => handleTmdbTypeChange('movie')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs cursor-pointer transition-[background-color,border-color,color]',
                    tmdbType === 'movie'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  电影
                </button>
                <button
                  type="button"
                  aria-pressed={tmdbType === 'tv'}
                  onClick={() => handleTmdbTypeChange('tv')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs cursor-pointer transition-[background-color,border-color,color]',
                    tmdbType === 'tv'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  电视剧
                </button>
              </div>

              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    aria-label="TMDB 排序方式"
                    className="mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] cursor-pointer whitespace-nowrap"
                  >
                    <ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                    <span>{optionLabel(sortFields, sortField)}</span>
                    {sortDir === 'asc' ? (
                      <ArrowUp className="h-3 w-3 text-[var(--accent-text)]" />
                    ) : (
                      <ArrowDown className="h-3 w-3 text-[var(--accent-text)]" />
                    )}
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="start" className="min-w-[180px]">
                  <div className="px-2.5 py-1 mp-text-ui font-medium text-[var(--fg-muted)]">排序方式</div>
                  {sortFields.map(opt => (
                    <DropdownMenuItem
                      key={opt.value}
                      onSelect={() => handleTmdbSortFieldChange(opt.value)}
                      className="justify-between"
                    >
                      <span>{opt.label}</span>
                      {sortField === opt.value && <Check className="h-3.5 w-3.5 text-[var(--accent-text)]" />}
                    </DropdownMenuItem>
                  ))}
                  <DropdownMenuSeparator />
                  <div className="px-2 py-1 grid grid-cols-2 gap-1">
                    <button
                      type="button"
                      onClick={() => setSortBy(`${sortField}.desc`)}
                      className={cn(
                        'mp-tile mp-touch-target h-7 rounded-md text-xs inline-flex items-center justify-center gap-1 cursor-pointer',
                        sortDir === 'desc' && 'is-selected text-[var(--accent-text)] font-medium',
                      )}
                    >
                      <ArrowDown className="h-3 w-3" />
                      降序
                    </button>
                    <button
                      type="button"
                      onClick={() => setSortBy(`${sortField}.asc`)}
                      className={cn(
                        'mp-tile mp-touch-target h-7 rounded-md text-xs inline-flex items-center justify-center gap-1 cursor-pointer',
                        sortDir === 'asc' && 'is-selected text-[var(--accent-text)] font-medium',
                      )}
                    >
                      <ArrowUp className="h-3 w-3" />
                      升序
                    </button>
                  </div>
                </DropdownMenuContent>
              </DropdownMenu>

              {isTmdbDateDesc && (
                <button
                  type="button"
                  aria-pressed={includeUpcoming}
                  onClick={() => setIncludeUpcoming(v => !v)}
                  className={cn(
                    'mp-touch-target h-[28px] px-2.5 rounded-[7px] border inline-flex items-center gap-1 text-xs transition-colors duration-150 cursor-pointer whitespace-nowrap',
                    includeUpcoming
                      ? 'border-[var(--tile-selected-border)] bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                      : 'mp-tile border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  {includeUpcoming ? <CalendarCheck2 className="h-3 w-3" /> : <CalendarClock className="h-3 w-3" />}
                  <span>包含未上映</span>
                </button>
              )}
            </div>

            {renderToolbarTrailing(tmdbType === 'tv', true)}
          </div>

          {renderCollapsible(
            <>
              <FilterRow label="风格">
                {genreOptions.map(opt => (
                  <FilterChip key={opt.value} active={genre === opt.value} label={opt.label} onClick={() => setGenre(opt.value)} />
                ))}
              </FilterRow>

              {tmdbType === 'tv' && (
                <FilterRow label="平台">
                  {TMDB_TV_NETWORK_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={withNetwork === opt.value}
                      label={opt.label}
                      onClick={() => setWithNetwork(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              <FilterRow label="年份">
                {TMDB_YEAR_OPTIONS.map(opt => (
                  <FilterChip key={opt.value} active={year === opt.value} label={opt.label} onClick={() => setYear(opt.value)} />
                ))}
              </FilterRow>

              <FilterRow label="语言">
                {TMDB_LANGUAGE_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={language === opt.value}
                    label={opt.label}
                    onClick={() => setLanguage(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="评分" scrollOnMobile={false}>
                <div className="flex items-center gap-x-6 gap-y-2.5 flex-wrap w-full">
                  <div className="flex items-center gap-3 w-full min-w-0 sm:w-auto sm:min-w-[220px] flex-1 sm:max-w-[300px]">
                    <span className="text-[12px] text-[var(--fg-muted)] shrink-0">最低评分</span>
                    <Slider
                      min={0}
                      max={9}
                      step={0.5}
                      value={minScore}
                      onValueChange={setMinScore}
                      aria-label="最低评分"
                      formatTooltip={v => (v > 0 ? `≥ ${v.toFixed(1)}` : '不限')}
                      className="flex-1 min-h-[36px] sm:min-h-0"
                    />
                    <span className="text-[12px] tabular-nums text-[var(--fg-secondary)] w-11 text-right shrink-0">
                      {minScore > 0 ? `≥ ${minScore.toFixed(1)}` : '不限'}
                    </span>
                  </div>
                  <div className="flex items-center gap-3 w-full min-w-0 sm:w-auto sm:min-w-[260px] flex-1 sm:max-w-[380px]">
                    <span className="text-[12px] text-[var(--fg-muted)] shrink-0">最低评分数</span>
                    <Slider
                      min={0}
                      max={1000}
                      step={10}
                      value={Math.min(1000, Math.max(0, minVoteCount))}
                      onValueChange={v => setMinVoteCount(Math.max(0, Math.trunc(v)))}
                      aria-label="最低评分数滑块"
                      formatTooltip={v => (v > 0 ? `${v} 人起` : '不限')}
                      className="flex-1 min-h-[36px] sm:min-h-0"
                    />
                    <NumberInput
                      size="sm"
                      min={0}
                      step={10}
                      value={minVoteCount}
                      onValueChange={v => setMinVoteCount(Math.max(0, Math.trunc(v)))}
                      aria-label="最低评分数"
                      className="w-[136px] sm:w-[104px] min-h-[36px] sm:min-h-0 shrink-0"
                      inputClassName="min-w-[44px] min-h-[36px] sm:min-h-0"
                    />
                    <span className="text-[12px] text-[var(--fg-muted)] w-8 shrink-0">
                      {minVoteCount === 0 ? '不限' : '人起'}
                    </span>
                  </div>
                </div>
              </FilterRow>
            </>
          )}
        </div>
      )}

      {/* 2. 豆瓣 紧凑单行顶条 + 可折叠 6 维筛选 */}
      {source === 'douban' && (
        <div key="discover-douban" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <div className="mp-tab-groove inline-flex items-center gap-0.5 p-[2px]">
                <button
                  type="button"
                  aria-pressed={doubanType === 'movies'}
                  onClick={() => setDoubanType('movies')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs cursor-pointer transition-[background-color,border-color,color]',
                    doubanType === 'movies'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  电影
                </button>
                <button
                  type="button"
                  aria-pressed={doubanType === 'tvs'}
                  onClick={() => setDoubanType('tvs')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs cursor-pointer transition-[background-color,border-color,color]',
                    doubanType === 'tvs'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  剧集
                </button>
              </div>

              <CompactMenuSelect
                ariaLabel="豆瓣排序方式"
                icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={doubanSort}
                options={DOUBAN_SORT_OPTIONS}
                onChange={setDoubanSort}
              />
            </div>

            {renderToolbarTrailing(true, true)}
          </div>

          {renderCollapsible(
            <>
              <FilterRow label="风格">
                {DOUBAN_GENRE_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={doubanGenre === opt.value}
                    label={opt.label}
                    onClick={() => setDoubanGenre(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="地区">
                {DOUBAN_ZONE_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={doubanZone === opt.value}
                    label={opt.label}
                    onClick={() => setDoubanZone(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="年代">
                {DOUBAN_YEAR_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={doubanYear === opt.value}
                    label={opt.label}
                    onClick={() => setDoubanYear(opt.value)}
                  />
                ))}
              </FilterRow>
            </>
          )}
        </div>
      )}

      {/* 3. Bangumi 紧凑单行顶条（索引筛选 + 每日放送双模） */}
      {source === 'bangumi' && (
        <div key="discover-bangumi" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <div className="mp-tab-groove inline-flex items-center gap-0.5 p-[2px]">
                <button
                  type="button"
                  aria-pressed={bangumiMode === 'index'}
                  onClick={() => setBangumiMode('index')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs cursor-pointer transition-[background-color,border-color,color]',
                    bangumiMode === 'index'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  索引筛选
                </button>
                <button
                  type="button"
                  aria-pressed={bangumiMode === 'calendar'}
                  onClick={() => setBangumiMode('calendar')}
                  className={cn(
                    'mp-touch-target h-[24px] px-2.5 rounded-[5px] text-xs inline-flex items-center gap-1 cursor-pointer transition-[background-color,border-color,color]',
                    bangumiMode === 'calendar'
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  <Calendar className="h-3 w-3" />
                  <span>每日放送</span>
                </button>
              </div>

              {bangumiMode === 'index' && (
                <CompactMenuSelect
                  ariaLabel="Bangumi 排序方式"
                  icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                  value={bangumiSort}
                  options={BANGUMI_SORT_OPTIONS}
                  onChange={setBangumiSort}
                />
              )}
            </div>

            {renderToolbarTrailing(false, bangumiMode === 'index')}
          </div>

          {bangumiMode === 'calendar' ? (
            <div className="pt-2 border-t border-[var(--mp-hairline)]">
              <FilterRow label="星期">
                {BANGUMI_WEEKDAY_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={bangumiWeekday === opt.value}
                    label={opt.label}
                    badge={opt.value === TODAY_WEEKDAY ? '今日' : undefined}
                    onClick={() => setBangumiWeekday(opt.value)}
                  />
                ))}
              </FilterRow>
            </div>
          ) : (
            renderCollapsible(
              <>
                <FilterRow label="分类">
                  {BANGUMI_CAT_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={bangumiCat === opt.value}
                      label={opt.label}
                      onClick={() => setBangumiCat(opt.value)}
                    />
                  ))}
                </FilterRow>

                <FilterRow label="年份">
                  {BANGUMI_YEAR_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={bangumiYear === opt.value}
                      label={opt.label}
                      onClick={() => setBangumiYear(opt.value)}
                    />
                  ))}
                </FilterRow>
              </>
            )
          )}
        </div>
      )}

      {/* 4. AniList 紧凑单行顶条 + 可折叠 7 维筛选 */}
      {source === 'anilist' && (
        <div key="discover-anilist" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <CompactMenuSelect
                ariaLabel="AniList 排序方式"
                icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={anilistSort}
                options={ANILIST_SORT_OPTIONS}
                onChange={setAnilistSort}
              />
            </div>

            {renderToolbarTrailing(false, true)}
          </div>

          {renderCollapsible(
            <>
              <FilterRow label="格式">
                {ANILIST_FORMAT_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistFormat === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistFormat(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="风格">
                {ANILIST_GENRE_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistGenre === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistGenre(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="季度">
                {ANILIST_SEASON_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistSeason === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistSeason(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="年份">
                {ANILIST_YEAR_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistYear === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistYear(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="状态">
                {ANILIST_STATUS_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistStatus === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistStatus(opt.value)}
                  />
                ))}
              </FilterRow>

              <FilterRow label="国家">
                {ANILIST_COUNTRY_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={anilistCountry === opt.value}
                    label={opt.label}
                    onClick={() => setAnilistCountry(opt.value)}
                  />
                ))}
              </FilterRow>
            </>
          )}
        </div>
      )}

      {/* 5. 哔哩哔哩 紧凑单行顶条 + 可折叠筛选 */}
      {source === 'bilibili' && (
        <div key="discover-bilibili" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <CompactMenuSelect
                prefix="频道"
                ariaLabel="哔哩哔哩频道"
                icon={<Tv className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={biliChannel}
                options={BILI_CHANNEL_OPTIONS}
                onChange={handleBiliChannelChange}
              />
              <CompactMenuSelect
                ariaLabel="哔哩哔哩排序方式"
                icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={biliOrder}
                options={BILI_ORDER_OPTIONS}
                onChange={setBiliOrder}
              />
            </div>

            {renderToolbarTrailing(true, true)}
          </div>

          {renderCollapsible(
            <>
              {BILI_AREA_BY_CHANNEL[biliChannel] && (
                <FilterRow label="地区">
                  {BILI_AREA_BY_CHANNEL[biliChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={biliArea === opt.value}
                      label={opt.label}
                      onClick={() => setBiliArea(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {(biliChannel === 'bangumi' || biliChannel === 'guo') && (
                <FilterRow label="风格">
                  {BILI_STYLE_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={biliStyle === opt.value}
                      label={opt.label}
                      onClick={() => setBiliStyle(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              <FilterRow label="年份">
                {BILI_YEAR_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={biliYear === opt.value}
                    label={opt.label}
                    onClick={() => setBiliYear(opt.value)}
                  />
                ))}
              </FilterRow>

              {(biliChannel === 'bangumi' || biliChannel === 'guo' || biliChannel === 'tv') && (
                <FilterRow label="状态">
                  {BILI_FINISH_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={biliFinish === opt.value}
                      label={opt.label}
                      onClick={() => setBiliFinish(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {biliChannel === 'bangumi' && (
                <FilterRow label="配音">
                  {BILI_SPOKEN_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={biliSpoken === opt.value}
                      label={opt.label}
                      onClick={() => setBiliSpoken(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {(biliChannel === 'bangumi' || biliChannel === 'guo') && (
                <FilterRow label="版权">
                  {BILI_COPYRIGHT_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={biliCopyright === opt.value}
                      label={opt.label}
                      onClick={() => setBiliCopyright(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              <FilterRow label="付费">
                {BILI_PAY_OPTIONS.map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={biliPay === opt.value}
                    label={opt.label}
                    onClick={() => setBiliPay(opt.value)}
                  />
                ))}
              </FilterRow>
            </>
          )}
        </div>
      )}

      {/* 6. 腾讯视频 紧凑单行顶条 + 可折叠筛选 */}
      {source === 'tencentvideo' && (
        <div key="discover-tencentvideo" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <CompactMenuSelect
                prefix="频道"
                ariaLabel="腾讯视频频道"
                icon={<Tv className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={txChannel}
                options={TENCENT_CHANNEL_OPTIONS}
                onChange={handleTxChannelChange}
              />
              <CompactMenuSelect
                ariaLabel="腾讯视频排序方式"
                icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={txSort}
                options={TENCENT_SORT_BY_CHANNEL[txChannel] || TENCENT_SORT_BY_CHANNEL.tv}
                onChange={setTxSort}
              />
            </div>

            {renderToolbarTrailing(true, true)}
          </div>

          {renderCollapsible(
            <>
              {TENCENT_ITYPE_BY_CHANNEL[txChannel] && (
                <FilterRow label="类型">
                  {TENCENT_ITYPE_BY_CHANNEL[txChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={txItype === opt.value}
                      label={opt.label}
                      onClick={() => setTxItype(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {TENCENT_AREA_BY_CHANNEL[txChannel] && (
                <FilterRow label="地区">
                  {TENCENT_AREA_BY_CHANNEL[txChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={txArea === opt.value}
                      label={opt.label}
                      onClick={() => setTxArea(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              <FilterRow label="年份">
                {(txChannel === 'tv' ? TENCENT_TV_YEAR_OPTIONS : RECENT_10_YEAR_OPTIONS).map(opt => (
                  <FilterChip
                    key={opt.value}
                    active={txYear === opt.value}
                    label={opt.label}
                    onClick={() => setTxYear(opt.value)}
                  />
                ))}
              </FilterRow>

              {TENCENT_PAY_BY_CHANNEL[txChannel] && (
                <FilterRow label="资费">
                  {TENCENT_PAY_BY_CHANNEL[txChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={txPay === opt.value}
                      label={opt.label}
                      onClick={() => setTxPay(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}
            </>
          )}
        </div>
      )}

      {/* 7. 芒果TV 紧凑单行顶条 + 可折叠筛选 */}
      {source === 'mangguo' && (
        <div key="discover-mangguo" className={cn('mp-well px-3 py-2', FILTER_PANEL_CLASS)}>
          <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <CompactMenuSelect
                prefix="频道"
                ariaLabel="芒果TV频道"
                icon={<Tv className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={mgChannel}
                options={MANGGUO_CHANNEL_OPTIONS}
                onChange={handleMgChannelChange}
              />
              <CompactMenuSelect
                ariaLabel="芒果TV排序方式"
                icon={<ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />}
                value={mgSort}
                options={MANGGUO_SORT_OPTIONS}
                onChange={setMgSort}
              />
            </div>

            {renderToolbarTrailing(true, true)}
          </div>

          {renderCollapsible(
            <>
              {MANGGUO_KIND_BY_CHANNEL[mgChannel] && (
                <FilterRow label="类型">
                  {MANGGUO_KIND_BY_CHANNEL[mgChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={mgKind === opt.value}
                      label={opt.label}
                      onClick={() => setMgKind(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {MANGGUO_AREA_BY_CHANNEL[mgChannel] && (
                <FilterRow label="地区">
                  {MANGGUO_AREA_BY_CHANNEL[mgChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={mgArea === opt.value}
                      label={opt.label}
                      onClick={() => setMgArea(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {(mgChannel === 'tv' || mgChannel === 'movie') && (
                <FilterRow label="年份">
                  {RECENT_10_YEAR_OPTIONS.map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={mgYear === opt.value}
                      label={opt.label}
                      onClick={() => setMgYear(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}

              {MANGGUO_PAY_BY_CHANNEL[mgChannel] && (
                <FilterRow label="付费">
                  {MANGGUO_PAY_BY_CHANNEL[mgChannel].map(opt => (
                    <FilterChip
                      key={opt.value}
                      active={mgPay === opt.value}
                      label={opt.label}
                      onClick={() => setMgPay(opt.value)}
                    />
                  ))}
                </FilterRow>
              )}
            </>
          )}
        </div>
      )}

      {/* 2:3 电影院级自适应海报网格 (minItemWidth=144, gap=16) */}
      {listQuery.isLoading ? (
        <ProgressiveGrid minItemWidth={144} gap={16}>
          {Array.from({ length: 18 }).map((_, idx) => (
            <Skeleton key={idx} className="aspect-[2/3] w-full rounded-[12px]" />
          ))}
        </ProgressiveGrid>
      ) : listQuery.isError && visibleItems.length === 0 ? (
        <QueryErrorState
          title="数据源连接异常"
          error={listQuery.error}
          onRetry={() => void listQuery.refetch()}
          retrying={listQuery.isFetching}
        />
      ) : visibleItems.length === 0 ? (
        <EmptyState
          icon={<Film className="h-8 w-8" />}
          title="暂无匹配的影视内容"
          description="可尝试放宽筛选维度或切换其他数据源。"
          action={
            activeFilterCount > 0 ? (
              <Button variant="secondary" size="sm" onClick={resetFilters}>
                重置筛选
              </Button>
            ) : undefined
          }
        />
      ) : (
        <>
          <ProgressiveGrid minItemWidth={144} gap={16}>
            {visibleItems.map((item, idx) => (
              <MediaCard
                key={`${resolveMediaRouteId(item, source)}-${idx}`}
                item={item}
                fallbackSource={source}
                fallbackType={endpointInfo.fallbackType}
                headingLevel="h2"
                subscribed={isMediaInSubscribedSet(item, subscribedKeys)}
                onSubscribe={handleCardSubscribe}
              />
            ))}
          </ProgressiveGrid>

          {listQuery.isFetchNextPageError ? (
            <div className="mp-well px-3.5 py-2.5 flex items-center justify-between gap-3 text-xs">
              <span className="inline-flex items-center gap-1.5 text-[var(--status-err)] min-w-0">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span className="truncate">
                  加载第 {loadedPageCount + 1} 页失败：
                  {listQuery.error instanceof Error && listQuery.error.message
                    ? listQuery.error.message
                    : '上游影视数据源响应超时或异常'}
                </span>
              </span>
              <Button
                size="xs"
                variant="secondary"
                loading={listQuery.isFetchingNextPage}
                onClick={() => void listQuery.fetchNextPage()}
                className="mp-touch-target shrink-0"
              >
                {!listQuery.isFetchingNextPage && <RefreshCw className="h-3 w-3" />}
                重试翻页
              </Button>
            </div>
          ) : (
            <InfiniteScrollSentinel
              hasMore={hasMore}
              isLoadingMore={listQuery.isFetchingNextPage}
              onLoadMore={() => {
                void listQuery.fetchNextPage()
              }}
              loadedCount={visibleItems.length}
              nextPageNumber={loadedPageCount + 1}
            />
          )}
        </>
      )}

      {/* 电视剧多季订阅弹窗 */}
      {seasonSubTarget && (
        <SubscribeSeasonDialog
          open={Boolean(seasonSubTarget)}
          onOpenChange={open => {
            if (!open) setSeasonSubTarget(null)
          }}
          media={seasonSubTarget}
          subscribes={subscribesQ.data}
          onOpenEdit={sub => {
            setSubTarget(null)
            setEditingSub(sub)
          }}
        />
      )}

      {/* 电影一键订阅 / 编辑已有订阅弹窗 */}
      <SubscribeFormDialog
        open={Boolean(subTarget || editingSub)}
        onOpenChange={open => {
          if (!open) {
            setSubTarget(null)
            setEditingSub(null)
          }
        }}
        subscribe={editingSub}
        media={editingSub ? undefined : subTarget || undefined}
      />
    </div>
  )
}
