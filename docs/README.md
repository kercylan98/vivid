# Vivid 文档站

使用 Next.js 静态导出与 Fumadocs。默认英文，中文位于 `/zh`；正文与导航按语言独立生成，静态搜索包含中英文索引。

```sh
pnpm install --frozen-lockfile
pnpm dev
```

## 内容与目录

- `content/docs/topic.mdx`：英文正文；同目录 `topic.zh.mdx`：中文正文。
- `meta.json`：英文目录；`meta.zh.json`：中文目录。七个主题组按使用顺序组织，每篇正文只归属一组。
- `(start)` 等括号目录只组织导航，不改变正文 URL。中文链接使用 `/zh/docs/...`，英文链接使用 `/docs/...`。
- 新增或更新功能时同时维护两种语言，保留 API、示例、默认值和失败边界，不用语言回退隐藏缺失译文。

## 验证

```sh
pnpm check:content
pnpm types:check
pnpm lint
```

内容校验使用实际 Fumadocs loader 与 MDX 编译器，检查正文解析、翻译覆盖、主题目录完整性、重复页面、语言切换路径、页面链接及章节锚点。类型检查仅生成内容声明和路由类型，不执行 `next build`。

本地预览可核对 `/docs`、`/zh/docs`、搜索和亮暗切换；设置 `BASE_PATH=/vivid` 可验证 GitHub Pages 子路径。语言切换保留对应文章；主题切换从按钮位置扩散，不支持原生 View Transition 或开启减少动态效果时直接切换。

## 发布

仅在明确需要构建或部署时执行 `pnpm build`：先验证双语正文、导航和链接，再导出包含两种语言的搜索索引并执行静态导出。GitHub Pages 工作流设置 `BASE_PATH=/vivid`，上传 `out`。日常内容修改不自动构建或部署。
