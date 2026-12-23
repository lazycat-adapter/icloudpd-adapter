# iCloud 照片同步 (iCloudPD)

基于开源项目 [icloud_photos_downloader](https://github.com/icloud-photos-downloader/icloud_photos_downloader) 的懒猫微服应用（包名 `peter.lazycat.app.icloudpd`）。

## 特性

- **官方内核跟随更新**：基于 `docker.io/icloudpd/icloudpd:${SOURCE_VERSION}` 构建，版本完全对齐上游 Release（无 `major_offset`）。
- **零依赖 Go 中文 Web 控制台**（`image/cmd/server`）：
  - 支持配置 Apple ID、服务器区域（云上贵州 `cn` / 国际 `com`）、定时同步间隔、照片/Live Photo 尺寸、目录命名格式、相册过滤与 ADP 端到端加密访问。
  - 可视化选择懒猫微服网盘保存目录（`/mnt/home`）。
  - 通过上游内置 `--password-provider webui` / `--mfa-provider webui` / `--webui-api` 实现网页端提交密码与 6 位 2FA 验证码，**不保存明文 Apple ID 密码**。
  - 实时日志与最近下载记录展示，支持一键立即同步 / 停止 / 清除登录态。
- **数据持久化**：`/lzcapp/var/data:/data`（配置与 Cookie）、`/lzcapp/run/mnt/home:/mnt/home`（懒猫微服网盘照片直存）。
- **多用户隔离**：`user_app: true`，每位微服用户拥有独立配置、Cookie 与个人网盘同步目录。

发布策略：接入 `lazycat-action` 自动跟踪上游 semver tag、构建镜像并提交商店审核（`.github/workflows/update.yml`）。

本地构建命令：`lzc-cli project build`。
