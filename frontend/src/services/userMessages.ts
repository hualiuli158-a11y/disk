import { ApiError } from './api';

export type MessageContext = 'general' | 'login' | 'register';

function hasSpecificServerMessage(message: string, status: number): boolean {
  const trimmed = message.trim();
  return !!trimmed && trimmed !== `请求失败（HTTP ${status}）` && !/^[a-zA-Z0-9_.]+:\s/.test(trimmed);
}

export function userErrorMessage(cause: unknown, context: MessageContext = 'general'): string {
  if (cause instanceof ApiError) {
    if (context === 'login' && cause.status === 401) return '用户名或密码不正确，请重新输入。';
    if (context === 'register' && (cause.code === 20003 || cause.code === 'CONFLICT' || cause.status === 409)) {
      return '这个用户名已经被使用，请换一个。';
    }
    if (cause.code === 'QUOTA_EXCEEDED' || cause.status === 507) {
      return hasSpecificServerMessage(cause.message, cause.status)
        ? cause.message
        : '剩余存储空间不足，请清理回收站或删除不需要的文件后再试。';
    }
    if (cause.code === 10001 || cause.code === 'BAD_REQUEST' || cause.message === '入参错误') {
      if (hasSpecificServerMessage(cause.message, cause.status) && cause.message !== '入参错误') {
        return cause.message;
      }
      if (context === 'register') return '注册信息有误，请检查用户名（2–64 字符）和密码要求。';
      if (context === 'login') return '请输入正确的用户名和密码。';
      return '提交的信息有误，请检查后重试。';
    }
    if (cause.status === 429) {
      // 保留后端返回的精准提示（如登录失败锁定 15 分钟、并发上传任务数达上限等）
      return hasSpecificServerMessage(cause.message, 429) ? cause.message : '操作太频繁，请稍后再试。';
    }
    if (cause.status === 413) {
      return hasSpecificServerMessage(cause.message, 413) ? cause.message : '文件或正文内容超过系统允许的大小上限。';
    }
    if (cause.status >= 500) return '服务暂时不可用，请稍后重试。';
    return cause.message;
  }
  if (cause instanceof TypeError) return '网络连接失败，请检查网络后重试。';
  return '操作失败，请稍后重试。';
}
