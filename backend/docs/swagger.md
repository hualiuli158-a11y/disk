# Swagger 接口文档访问说明

本地开发环境下（`APP_ENV=development`），Swagger 默认开启，访问地址：

- `http://127.0.0.1:8080/swagger/index.html#/`

> 如在 `.env` 中配置了 `SWAGGER_USERNAME` 与 `SWAGGER_PASSWORD`，访问时需输入对应的 Basic Auth 账号密码；生产环境（`APP_ENV=production`）默认关闭 Swagger。
