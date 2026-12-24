import http from './index'

export interface SystemConfig {
  log_retention_days: string
  log_cleanup_enabled: string
  /** 路由过程（候选路由到/跳过/重试）保留时长：留空 = 跟随原始请求数据保留时长同步清理，0 = 跟随日志保留天数 */
  route_process_ttl_hours: string
  request_body_ttl_hours: string
  retry_fail_ttl_hours: string
  request_data_save_level: string
  timeout_min_seconds: string
  timeout_max_seconds: string
  circuit_breaker_probe_interval_minutes: string
  circuit_breaker_probe_throttle_seconds: string
  channel_model_refresh_interval_minutes: string
  models_dev_enabled: string
  models_dev_file: string
  models_dev_source_url: string
  models_dev_refresh_interval_minutes: string
  /** 数据脱敏开关：'1' 开启，'0' 关闭（默认） */
  masking_enabled: string
}

export const systemApi = {
  /** 获取系统配置 */
  getConfig() {
    return http.get<{ success: boolean; data: SystemConfig }>('/config/system')
  },
  /** 更新系统配置 */
  updateConfig(data: Partial<SystemConfig>) {
    return http.put<{ success: boolean; data?: SystemConfig; error?: string }>('/config/system', data)
  }
}
