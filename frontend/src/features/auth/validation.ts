const encoder = new TextEncoder();

export function registrationError(username: string, password: string): string | null {
  const trimmedUsername = username.trim();
  if (!trimmedUsername) return '请输入用户名。';
  const usernameChars = Array.from(trimmedUsername).length;
  if (usernameChars < 2) return '用户名至少需要 2 个字符。';
  if (usernameChars > 64) return '用户名不能超过 64 个字符。';
  if (Array.from(password).length < 8) return '密码至少需要 8 个字符。';
  if (encoder.encode(password).length > 72) return '密码太长，请缩短后重试（最多 72 字节）。';
  if (!password.trim()) return '密码不能只包含空格。';
  return null;
}
