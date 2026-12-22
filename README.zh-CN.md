# My AI Gateway（MAG）

[English](README.md) | **中文**

<img width="2560" height="1187" alt="image" src="https://github.com/user-attachments/assets/b9e97f74-13a7-41b1-bc04-49be7353d510" />

个人统一 AI 网关，提供多渠道聚合、模型路由、负载均衡、熔断保护与 API Key 管理能力。对外暴露 OpenAI / Anthropic 兼容接口，将多个 AI 供应商统一为单一入口。

## 功能特性

- **渠道管理** — 配置多个 AI 供应商（OpenAI、Anthropic 等），每个渠道支持多个 API Key，支持拖拽排序
- **模型路由** — 自定义对外模型名称，关联多个渠道模型，支持 failover / random / round-robin 负载均衡策略
- **熔断保护** — 渠道级（按 API Key）+ 模型级两层熔断，自动隔离故障渠道，支持可配置重试次数与熔断时长、熔断状态展示与手动恢复
- **多模态规则** — 通过正则表达式匹配模型名称，自动标记模型支持的输入类型（text / image / audio / video），支持视频与音频内容的路由判断
- **模型继承** — 入口模型可继承另一个入口模型的渠道关联关系，减少重复配置
- **规则匹配关联** — 入口模型可用「名称 + 匹配表达式」（普通词 / 正则 / 混合）建立动态模型集合，命中的渠道模型在请求时解析，渠道模型增减后集合自动跟随；动态小组（模型小组的规则形态）还支持限定匹配的渠道范围（默认全部渠道）
- **提示注入** — 按模型配置提示注入规则（注入角色、位置、内容、优先级），请求预处理时自动注入
- **API Key 管理** — 网关层面的密钥管控，支持启用/禁用、分享链接生成与回收
- **请求日志** — 全链路请求追踪，支持重试链路缩进展示、SSE 实时推送、原始请求数据按需加载与 JSON 文件下载
- **聊天界面** — 内置聊天对话界面，支持图片上传与多模态输入展示，支持 OpenAI / Anthropic 协议直连与思考块（thinking）多轮传递
- **模型测试** — Playground 在线调试模型响应，支持流式输出、多模态输入、首字节响应时间与准确 Token 统计
- **仪表盘** — 请求量、耗时、Token 消耗等统计图表，支持月度统计与排行榜周期筛选
- **管理后台** — Web 控制台，渠道/模型/密钥/多模态规则/系统配置一站式管理
- **分享功能** — 通过分享链接将 API Key 能力共享给他人
- **系统配置** — 日志保留天数、自动清理开关、原始请求数据 TTL 等可配置
- **国际化** — 支持简体中文与英文界面

## 技术栈

| 层 | 技术 |
|---|---|
| 后端 | Java 17、Spring Boot 3.2、MyBatis-Plus 3.5 |
| 数据库 | SQLite（默认，零配置，文件级存储，支持 WAL 模式）/ MySQL 8+（可选，通过环境变量启用） |
| 前端 | Vue 3、Vite 5、Pinia、TypeScript、Vue Router 4 |
| 部署 | Docker Compose（Go 后端统一入口） |

## 项目结构

```
my-ai-api/
├── src/                              # 后端源码
│   └── main/java/com/myai/gateway/
│       ├── MyAiGatewayApplication.java
│       ├── config/                   # 配置类（鉴权、JWT、MyBatis、Jackson、异步、时区等）
│       ├── controller/               # REST API
│       │   └── api/                  # /v1 (OpenAI/Anthropic 兼容)、管理后台、Share API
│       ├── entity/                   # 数据实体（12 个实体：渠道、模型、密钥、日志、熔断、多模态规则、提示注入等）
│       ├── mapper/                   # MyBatis-Plus Mapper
│       ├── relay/                    # AI 接口转发核心
│       │   ├── balancer/             # 负载均衡（Failover / Random / RoundRobin）
│       │   ├── circuit/              # 熔断状态与配置管理
│       │   ├── transformer/          # 协议转换（OpenAI ↔ Anthropic 格式互转）
│       │   │   ├── protocol/         # 协议翻译器
│       │   │   └── registry/         # 翻译器注册与状态管理
│       │   ├── stream/               # SSE 流式响应管理
│       │   ├── LatencyTracker.java   # 延迟追踪
│       │   └── StreamContentManager.java # 流式内容拼接管理
│       ├── service/                  # 业务逻辑层（渠道、模型、密钥、日志、熔断、统计、多模态规则等）
│       ├── schedule/                 # 定时任务（日志清理）
│       └── dto/                      # 数据传输对象
├── src/test/                         # 单元测试
│   └── java/com/myai/gateway/
│       ├── config/
│       ├── controller/api/
│       ├── relay/
│       │   ├── balancer/
│       │   ├── LatencyTrackerTest.java
│       │   ├── RelayServiceTest.java
│       │   └── StreamContentManagerTest.java
│       └── service/
├── frontend/                         # 前端源码（Vue 3 + Vite 5）
│   ├── src/
│   │   ├── api/                      # HTTP 请求封装（12 个模块：渠道、模型、密钥、日志、认证、仪表盘、聊天、分享、多模态、提示注入、系统、上传）
│   │   ├── views/                    # 页面组件（Dashboard、渠道、模型、密钥、日志、Playground、设置、分享）
│   │   ├── components/               # 公共组件
│   │   │   ├── channel/              # 渠道相关组件
│   │   │   ├── chat/                 # 聊天对话组件
│   │   │   ├── common/               # 通用组件（对话框、搜索选择、JSON 查看器等）
│   │   │   └── layout/               # 布局组件
│   │   ├── composables/              # 组合式函数（认证、对话框、国际化）
│   │   ├── router/                   # 路由配置
│   │   ├── stores/                   # Pinia 状态管理（Loading、语言、主题）
│   │   ├── locales/                  # 国际化（zh-CN / en-US）
│   │   ├── assets/
│   │   │   ├── icons/                # SVG 图标库
│   │   │   └── styles/               # 全局样式
│   │   ├── types/                    # TypeScript 类型定义
│   │   └── utils/                    # 工具函数
│   └── Dockerfile                    # 旧版独立前端容器构建（Compose 已不再使用）
├── data/                             # SQLite 数据文件（运行时自动创建；MySQL 数据在 data/mysql）
├── .agents/                          # Agent 工作区
├── pom.xml                           # Maven 项目配置
├── Dockerfile                        # 前后端一体化镜像（多阶段构建）
├── docker-compose.yml                # 服务编排
└── .env.compose.example              # 环境变量示例
```

## 本地开发

### 前置要求

- JDK 17+
- Maven 3.9+
- Node.js 20+

### 1. 启动后端

```bash
cd my-ai-api
mvn spring-boot:run
```

后端运行在 `http://localhost:1399`，SQLite 数据库文件自动创建在 `data/gateway.db`。

管理界面为 Vue 构建产物，后端不再内嵌单文件控制台。先构建前端并让后端指向其目录：

- 构建：`cd frontend && npm install && npm run build`（Docker 镜像会自动构建）。
- 启动后端时设置 `MAG_STATIC_DIR` 指向 `frontend/dist`（Docker 镜像默认为 `/app/static`）。
- 浏览器访问 `http://localhost:1399/`；未部署前端时后端会返回部署提示。

### 2. 启动前端

```bash
cd frontend
npm install
npm run dev
```

前端运行在 `http://localhost:3990`，已配置代理转发到后端 1399 端口。

### 3. 首次使用

1. 浏览器访问 `http://localhost:3990`
2. 首次进入会提示创建管理员账号
3. 登录后在「渠道管理」添加 AI 供应商渠道并配置 API Key
4. 在「模型管理」创建对外模型并关联渠道模型，设置路由策略
5. 即可通过 `/v1/chat/completions` 等接口调用

## Docker Compose 部署

### 前置要求

- Docker 24+
- Docker Compose v2+

### 1. 准备环境变量

```bash
cp .env.compose.example .env.compose
```

默认配置即可；如需更换对外端口，修改 `FRONTEND_PORT`。

### 2. 构建并启动

```bash
docker compose up -d --build
```

从旧版双容器部署升级时，首次启动请清理被移除的旧前端服务，避免它继续占用
`FRONTEND_PORT`：

```bash
docker compose down --remove-orphans
docker rm -f my-ai-frontend 2>/dev/null || true
docker compose up -d --build
```

第二条命令用于清理 Compose 项目元数据与当前目录不一致、因而未被 `down`
识别的旧容器；`update.sh` 已自动执行该清理。

### 3. 访问

- 管理后台：`http://localhost:3990`
- AI 接口：`http://localhost:3990/v1/chat/completions`

Vue 前端已由多阶段镜像构建并复制到后端镜像中，由 Go 后端直接托管，不再创建
独立的 Nginx 前端容器。对外仍使用原来的 `FRONTEND_PORT`（默认 3990），
所有请求共用一个入口。

| 路径 | 用途 |
|------|------|
| `/admin/api/*` | 管理后台 API |
| `/v1/*` | OpenAI / Anthropic 兼容 AI 接口 |
| `/api/share/*` | 分享接口 |
| `/uploads/*` | 文件上传 |
| `/*` | 前端 SPA 页面 |

### 4. 停止

```bash
docker compose down
```

### 数据持久化

SQLite 数据库文件挂载在 `./data/gateway.db`，容器重建不会丢失数据。

### 使用 MySQL（可选）

默认无需任何数据库配置，继续使用 SQLite。需要 MySQL 8+（或兼容的 MariaDB）时：

1. 在 `.env.compose` 中配置（分项或完整 DSN 二选一）：

   ```dotenv
   MAG_DB_DRIVER=mysql
   MAG_MYSQL_HOST=mysql
   MAG_MYSQL_PORT=3306
   MAG_MYSQL_USER=myai
   MAG_MYSQL_PASSWORD=change-me
   MAG_MYSQL_DATABASE=my_ai_gateway
   # 或者直接指定完整 DSN（优先级更高）：
   # MAG_MYSQL_DSN=myai:change-me@tcp(mysql:3306)/my_ai_gateway
   ```

2. 使用内置 MySQL 容器时，同时配置初始化变量（与上方账号密码保持一致）：

   ```dotenv
   MYSQL_ROOT_PASSWORD=change-me-root
   MYSQL_DATABASE=my_ai_gateway
   MYSQL_USER=myai
   MYSQL_PASSWORD=change-me
   ```

3. 启动（内置 MySQL 服务位于 `mysql` profile，默认不随 `docker compose up` 启动）：

   ```bash
   docker compose --profile mysql up -d --build
   ```

   `update.sh` 会检测 `MAG_DB_DRIVER=mysql` 并自动附加 `--profile mysql`。

说明：

- 连接外部 MySQL 时只需配置 `MAG_DB_DRIVER=mysql` 与 `MAG_MYSQL_*`，无需启用 `mysql` profile（主机地址不要填 `mysql`）。
- 首次启动会用 `internal/db/mysql_schema.sql` 与 `mysql_seed.sql` 自动建表并写入幂等种子数据；MySQL 数据持久化在 `./data/mysql`。
- 已有 SQLite 数据不会自动迁移到 MySQL，需通过管理后台重新配置或自行导出导入。
- `MAG_MYSQL_DSN` 中若未显式指定，程序会自动补齐 `charset=utf8mb4&collation=utf8mb4_bin`、UTC 时区与严格 `sql_mode`。

### 数据库维护（磁盘空间自动回收）

SQLite 默认（`auto_vacuum=NONE`）不会把释放的页归还给操作系统。现在网关会在启动时自动把数据库切换为
`auto_vacuum=INCREMENTAL`：升级后的首次启动会执行一次性 `VACUUM`，既启用该模式，也把历史日志清理遗留在文件内的
空闲页全部归还给磁盘。此后每 30 分钟的日志清理会通过 `PRAGMA incremental_vacuum` 释放本次 DELETE 产生的空闲页，
文件不再无限膨胀。无需任何手动操作。

若磁盘可用空间小于当前数据库文件大小，一次性转换会跳过并打印告警（`VACUUM` 需要约等于文件大小的临时空间）。
请清理出空间后重启，或在停止后端后手动执行：

```bash
docker compose down
sqlite3 data/gateway.db "PRAGMA auto_vacuum=INCREMENTAL; VACUUM;"
docker compose up -d
```

启动时的转换仅为磁盘空间优化，具备幂等性：数据库已处于增量模式时会直接跳过。执行前建议先备份 `data/gateway.db`。

### 常用命令

```bash
docker compose logs -f          # 查看日志
docker compose up -d --build    # 重建前后端一体化镜像
```

## API 使用示例

### OpenAI 兼容格式

```bash
curl http://localhost:3990/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -d '{
    "model": "your-model-name",
    "messages": [{"role": "user", "content": "Hello"}]
  }'
```

### Anthropic 兼容格式

```bash
curl http://localhost:3990/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: YOUR_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "your-model-name",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello"}]
  }'
```

### 向量（Embeddings）

`POST /v1/embeddings` 遵循 OpenAI Embeddings API。创建一个入口模型，其名称指向上游的
Embedding 模型（如 `text-embedding-3-small`），即可按常规调用——网关会转发到上游
`{base_url}/embeddings`，并将响应原样返回（`model` 会改回入口模型名）。

```bash
curl http://localhost:3990/v1/embeddings \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -d '{
    "model": "your-embedding-model",
    "input": "The quick brown fox"
  }'
```

`input` 与上游一致，支持字符串、字符串数组或 token 数组。Embeddings 不支持流式。
若不想让纯 Embedding 模型出现在 `GET /v1/models` 中，可在管理后台将其设为「隐藏」。

## 数据库迁移

数据库迁移脚本位于 `src/main/resources/update.sql`，采用版本化增量迁移方式（v1.0.0 ~ v1.27.0）。
应用启动时 `DatabaseMigrationRunner` 会自动检测并执行未应用的迁移。

使用 MySQL 时不会重放 `update.sql` 的历史增量块，而是由 `internal/db/mysql_schema.sql` 直接创建与 SQLite 迁移后等价的最终表结构，并用 `internal/db/mysql_seed.sql` 幂等写入 `db_schema_version` 与 `admin_config` 种子数据；启动过程可重复执行。

## 单元测试

```bash
mvn test
```

测试覆盖核心业务逻辑：负载均衡、熔断服务、模型路由、请求日志、统计服务、协议转换、流内容管理、延迟追踪、权限拦截等，不依赖外部服务。

## 许可证

个人项目，仅供学习参考。
