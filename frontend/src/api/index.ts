import axios from 'axios'
import type { AxiosInstance } from 'axios'

const http: AxiosInstance = axios.create({
  baseURL: '/admin/api',
  timeout: 30000,
  withCredentials: true, // 确保 session cookie 总是被携带（向后兼容）
  headers: {
    'Content-Type': 'application/json'
  }
})

// 请求拦截器：自动携带 JWT Token
http.interceptors.request.use(
  (config) => {
    const token = localStorage.getItem('admin_token')
    if (token) {
      config.headers.Authorization = `Bearer ${token}`
    }
    return config
  },
  (error) => Promise.reject(error)
)

// 标记是否正在处理 401 重定向，防止循环
let isRedirectingToLogin = false

// 响应拦截器：统一处理错误格式
http.interceptors.response.use(
  (response) => response,
  (error) => {
    // 主动取消（翻月/换筛选时废弃的旧请求）不是故障：原样抛出，
    // 让调用方用 ERR_CANCELED 判断并静默忽略。
    if (axios.isCancel(error)) {
      return Promise.reject(error)
    }
    if (error.response) {
      // 401 未登录 → 客户端导航到登录页，避免 full page reload 导致死循环
      if (error.response.status === 401 && !isRedirectingToLogin) {
        isRedirectingToLogin = true
        // 清除无效 token
        localStorage.removeItem('admin_token')
        // 动态 import router 避免循环依赖
        import('@/router').then(({ navigateToLogin }) => {
          navigateToLogin()
        })
        // 10秒后重置标志
        setTimeout(() => { isRedirectingToLogin = false }, 10000)
        return Promise.reject(Object.assign(new Error('未登录，请先登录'), { status: 401 }))
      }
      const msg = error.response.data?.error || error.response.data?.message || `请求失败 (${error.response.status})`
      // 保留 status 码到 Error 对象上，方便调用方区分（404 跳回 vs 其他错误留页）
      return Promise.reject(Object.assign(new Error(msg), { status: error.response.status }))
    }
    if (error.request) {
      // 请求已发出但没收到响应：区分「超时」与「连不上」。
      // 超时通常是查询太慢（如大数据量下的日志筛选），提示用户缩小范围；
      // 以前两者都报「网络错误」，会让用户误以为是后端挂了。
      if (error.code === 'ECONNABORTED' || error.code === 'ETIMEDOUT') {
        return Promise.reject(Object.assign(new Error('请求超时，请稍后重试或缩小筛选范围'), { timeout: true }))
      }
      return Promise.reject(new Error('网络错误，请检查服务器是否正常运行'))
    }
    return Promise.reject(error)
  }
)

export default http
