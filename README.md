# Silnav 静航

极简、快速的个人网址导航。前端保持纯 HTML/CSS/JavaScript，无数据库、无账号系统；Docker 版附带轻量数据接口，用于把网址、图标和拖动排序保存到 NAS。

## Docker Compose 安装

公开镜像不包含任何个人网址，支持 `linux/amd64` 和 `linux/arm64`。

```text
ghcr.io/xhui999w/silnav:latest
```

建议使用“目录挂载”，可以避免 Docker 在源文件不存在时误创建同名文件夹：

```yaml
services:
  silnav:
    image: ghcr.io/xhui999w/silnav:latest
    container_name: silnav
    restart: unless-stopped
    ports:
      - "8080:80"
    # 强烈建议开启：设置后，写入网址与排序需要携带令牌
    # environment:
    #   SILNAV_ADMIN_TOKEN: "请改成自己的长随机令牌"
    volumes:
      - ./config:/config:ro
      - ./data:/data
```

在 `compose.yml` 同级目录创建 `config` 和 `data` 文件夹，把自己的配置保存为 `config/sites.js`。如果页面会被不受信任的人访问，建议取消注释并设置管理令牌：

```bash
mkdir -p config data
docker compose pull
docker compose up -d
```

浏览器访问 `http://你的NAS-IP:8080`。挂载的 `config/sites.js`、`data/state.json` 和 `data/order.json` 保存在 NAS 本地，更新或重建容器不会覆盖个人网址、图标和排序。

为兼容旧版 Compose，镜像也会自动读取旧路径 `/usr/share/nginx/html/config/sites.js`；建议仍使用上面的新路径，以同时持久化拖动排序。

如果不需要预置配置，可删除 `volumes` 两行，启动后直接在页面中添加网址。

### 运行身份与数据目录权限

容器以非 root 用户 `silnav`（UID/GID 均为 1000）运行。启动脚本会在拉起服务前把数据目录的属主调整为该用户，通常无需手工处理。

若挂载目录所在的文件系统不允许改属主（个别网络挂载），启动日志会出现 `cannot chown /data, saving may fail` 警告，此时保存网址会失败。可在宿主机上手工授权后重启容器：

```bash
chown -R 1000:1000 data
```

### 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `SILNAV_ADMIN_TOKEN` | 空 | 设置后写入网址与排序需要携带 `Authorization: Bearer <令牌>`。**留空时任何能访问该页面的人都可以修改你的网址**，仅在完全可信的网络中使用 |
| `SILNAV_PORT` | `80` | 容器内监听端口。若运行环境不允许绑定 80，可改为 `8080`，并同步调整 `ports` 映射 |
| `SILNAV_DATA_DIR` | `/data` | 数据与备份目录 |
| `SILNAV_PUBLIC_DIR` | `/app/public` | 静态文件目录 |
| `SILNAV_CONFIG_FILE` | `/config/sites.js` | 私人配置路径 |

## 主要功能

- 静态前端，无数据库和大型依赖；左侧固定板块栏目，顶部时钟、农历与搜索框常驻固定，下方网址区独立滚动
- 支持滚轮切换板块（图标未溢出时滚轮直切上下板块，溢出时先滚动图标）与跨板块/跨文件夹实时检索
- NAS 网址支持 `internal` 内网地址和 `external` 外网地址；自动识别访问环境，也可手动切换内网/外网
- 无需进入编辑模式即可拖动排序，拖动图标悬停到另一图标上可生成 2×2 文件夹，支持文件夹内排序、拖出文件夹与右键解散
- 支持左侧板块拖动排序、右键重命名，以及把网址图标直接拖到左侧其他板块移动分类
- 内置适配 Cloudflare 反代的网络测速：自动识别 CF 边缘节点（`CF-Ray`）、自适应分块多线程测最高载入速度/平均速度/延迟抖动，并保存最近测速对比记录
- 配置 JSON 导入、导出、异常数据保护与 NAS 历史备份恢复（自动保留最近 10 个版本）
- 默认彩色首字图标与自定义文字图标，不批量请求外部服务；支持单个网址一键获取图标与本地图片压缩
- “修复缺失图标”只补空白图标，不覆盖已有图片或文字图标
- 多设备同时编辑时使用数据修订号阻止静默覆盖
- 深色（默认）、清亮、暖色三套主题；桌面、平板与手机响应式布局

## `sites.js` 配置

公开镜像先加载通用空白配置 `/sites.js`，随后加载可选的私人覆盖配置 `/config/sites.js`。私人文件中的 `NAV_CONFIG` 会覆盖通用配置。

NAS 双地址示例：

```js
window.NAV_CONFIG = {
  nas: [
    {
      name: "MoviePilot",
      internal: "http://192.168.1.100:3000",
      external: "https://movie.example.com"
    }
  ]
};
```

普通分类示例：

```js
window.NAV_CONFIG = {
  external: {
    categories: [
      {
        name: "常用网站",
        links: [{ name: "示例", url: "https://example.com" }]
      }
    ]
  }
};
```

主要字段：

- `title` / `logo`：页面标题和左上角标识
- `searchEngine` / `searchEngines`：默认搜索引擎和可选引擎
- `internalHosts` / `internalIpPrefixes`：内网环境识别规则
- `nas`：支持内外网双地址的 NAS 入口
- `internal.categories` / `external.categories`：不同网络环境的普通分类
- `icon`：可选图片地址或 Data URL；留空时显示名称首字

## Docker 命令安装

```bash
docker run -d \
  --name silnav \
  --restart unless-stopped \
  -p 8080:80 \
  -v /你的NAS路径/config:/config:ro \
  -v /你的NAS路径/data:/data \
  ghcr.io/xhui999w/silnav:latest
```

需要令牌保护时，在命令中额外加入 `-e SILNAV_ADMIN_TOKEN='请改成自己的长随机令牌'`。

## 数据与隐私

- 公开仓库和容器镜像不包含作者的个人网址、内网 IP 或端口
- Docker 版会把页面内新增、修改、删除的网址和图标保存到 NAS 的 `data/state.json`
- 各电脑访问同一个 Silnav 容器时共享网址、图标和隐藏状态；浏览器本地数据仅用于离线回退与旧版迁移
- 升级后若 NAS 尚无 `state.json`，首次使用带有旧版本地数据的浏览器访问时会自动迁移到 NAS
- 使用导出功能可以额外备份或迁移配置
- NAS 上的私人 `config/sites.js` 建议只读挂载，不要提交到公开仓库
- 拖动排序保存在 `data/order.json`；网址与图标保存在 `data/state.json`；设置 `SILNAV_ADMIN_TOKEN` 后写入接口受令牌保护，不设置则直接保存

## 其他部署方式

前端文件仍可部署到任意静态服务器或 GitHub Pages，但静态部署无法把拖动排序写回服务器；Docker 部署才支持 NAS 持久化排序。
