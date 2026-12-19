# 发布流程

> 返回 [README](../README.md)

一次发版三处同步，**版本号必须一致**：

| 产物 | 去处 | 版本号来源 |
| --- | --- | --- |
| 源码 Release | GitHub Releases（只有源码，不附 `.fpk`） | `git tag vX.Y.Z` |
| Docker 镜像 `ghcr.io/haihaipypy/autodocker` | Docker Hub / GHCR | `git tag vX.Y.Z` |
| 飞牛应用包 `Autodocker.fpk` | 飞牛开发者中心 → 应用中心上架 | `fnos/manifest` 的 `version` |

Release 只发布源码与更新说明；飞牛用户从应用中心搜索「Docker 更新助手」安装或升级。

## 一、改版本号

`fnos/manifest` 三处一起改：

| 位置 | 用途 |
| --- | --- |
| `version` | 飞牛应用中心显示的版本 |
| `changelog` | 更新说明，**单行，只写本版本** |
| `platform` / `resource` 等 | 与版本无关，一般不动 |

`changelog` 是单行字符串，**只写当前这一个版本**用户能感知的变化：
飞牛应用中心「版本说明」会把整行原样展示，历史版本全部堆在一起会撑成长篇，
旧版本说明不需要在这里重复。发版前把上一版的内容整行替换掉，不要往后接：

```
changelog = 本次版本更新内容……（只此一版）
```

同时把 README 与 docs 里出现的旧版本号（镜像标签示例等）一并更新。

## 二、本地校验

```bash
go test ./... && go vet ./... && gofmt -l .
node --check web/app.js
```

`gofmt -l .` 应该什么都不输出。

## 三、打飞牛应用包

手测包只打 x86，一次成型，不需要还原 `manifest`：

```bash
./build-fpk.sh                                          # 脚本内已删旧二进制
mv Autodocker.fpk dist/Autodocker-x86-<版本>.fpk
```

正式上架应用中心时再补打 ARM。一个 `.fpk` 只能声明一种架构（`manifest` 的 `platform`
是 `x86` 或 `arm`），所以要给两种机型各打一个包，作为**同一个应用、同一个版本**的
两次提交一起上传；应用中心会按设备架构自动分发。包里的二进制是 Go 交叉编译的，
不能把 `platform` 写成 `all`。

脚本每次都输出项目根目录的 `Autodocker.fpk`，**打完一个必须立刻改名**，否则第二个会覆盖第一个：

```bash
./build-fpk.sh                                          # x86（脚本内已删旧二进制）
mv Autodocker.fpk dist/Autodocker-x86-<版本>.fpk
./build-fpk.sh arm64                                    # ARM
mv Autodocker.fpk dist/Autodocker-arm-<版本>.fpk
sed -i 's/^platform .*$/platform              = x86/' fnos/manifest   # 脚本会改成 arm，记得还原
```

> **编译前先删旧二进制。** `go build -o` 在目标文件已存在且 build ID 相同时会跳过写入，
> 结果打出来的包还是上一版的程序。脚本开头已做这一步，手动另起构建时才需要自己删。

两个包都解包核对一遍，确认 `manifest` 的 `platform` 与包内二进制架构一致：

```bash
tar -tzf dist/Autodocker-x86-<版本>.fpk | head -30
# manifest 里 platform = x86，app.tgz 内 autodocker 是 x86_64
# ARM 包对应 platform = arm，二进制是 aarch64
```

`.fpk` **不进 git**（每个 6 MB 左右），上传到飞牛开发者中心；不放进 GitHub Release。

> 签名包用 `FNPACK=/c/Users/akira/.workbuddy/binaries/fnpack/fnpack-1.3.4.exe ./build-fpk.sh`
> 打（默认脚本会自动选这个支持 `cert` 的版本），证书提前用
> `fnpack cert import -key developer.key -crt developer.crt` 导入。

## 四、推送代码

```bash
git add -A
git commit -m "release: v1.2.3"
git push origin main
```

先推 main，确认 Actions 里的 `Build & Push Image` 跑通了，再打 tag。
反过来的话 `latest` 会先指向一个还没验证过的版本。

## 五、打 tag 触发镜像构建

```bash
git tag v1.2.3
git push origin v1.2.3
```

| 触发 | 产物标签 |
| --- | --- |
| push 到 `main` | `main`、`sha-xxxxxxx` |
| push tag `v1.2.3` | `1.2.3`、`1.2`、**`latest`**、`sha-xxxxxxx` |
| Pull Request | 只构建校验，不推送 |
| Actions 页面手动触发 | 同 main |

> `latest` 只在打 tag 时移动。分支构建不抢这个名字，否则 main 上的半成品会直接
> 成为用户拉到的「最新版」。

会构建 `linux/amd64` + `linux/arm64` 双架构（飞牛有 x86 也有 ARM 机型），
**同时推到 Docker Hub 与 GHCR**：

| 仓库 | 地址 | 说明 |
| --- | --- | --- |
| Docker Hub | `haihaipypy/autodocker` | **默认推荐**，国内快，能吃加速站；匿名拉取按 IP 限流 |
| GHCR | `ghcr.io/haihaipypy/autodocker` | 用仓库自带 `GITHUB_TOKEN` 推，不占 Docker Hub 配额 |

Docker Hub 那一段需要一次性配置两个 secret，见下一节；没配时 workflow 会自动只发 GHCR，
不会让流水线失败。

> GHCR 的包在**公开仓库**下默认就是可匿名拉取的，实测 `docker pull` 不需要额外改可见性。
> 若从包页面看到 private，再去 `Package settings → Change visibility` 改成 Public。

## 六、一次性配置 Docker Hub 发布

1. **建仓库**：登录 [hub.docker.com](https://hub.docker.com) → `Create repository` →
   名称填 `autodocker` → Visibility 选 **Public**。
2. **建 access token**：右上头像 → `Account settings` → `Personal access tokens` →
   `Generate new token` → 描述写 `github-actions` → 权限选 **Read & Write** → 复制（只显示一次）。
   **不要用登录密码**，密码在 CI 里既不能用也不安全。
3. **加 secrets**：GitHub 仓库 → `Settings` → `Secrets and variables` → `Actions` →
   `New repository secret`，加两条：

   | Name | Value |
   | --- | --- |
   | `DOCKERHUB_USERNAME` | 你的 Docker Hub 用户名（如 `haihaipypy`） |
   | `DOCKERHUB_TOKEN` | 上一步复制的 token |

4. 推一次 tag 验证：Docker Hub 仓库页的 `Tags` 里应该出现 `1.2.3`、`1.2`、`latest`、
   `main`、`sha-xxxxxxx`。

> 镜像名由 workflow 自动拼成 `<DOCKERHUB_USERNAME>/autodocker`，
> 换用户名只改 secret，不用动代码。
> 若 Docker Hub 账号属于某个组织，把 secret 填成 `组织名`，并确认该账号有推送权限。

## 七、建 Release（只发源码）

```bash
gh release create v1.2.3 --title "v1.2.3" --notes-file /tmp/notes.md
```

或者网页操作：仓库 → Releases → Draft a new release → 选 tag `v1.2.3` → 写说明 → 发布。
**不要上传 `Autodocker.fpk` 或其他附件。**

Release 说明按「新增 / 改进 / 修复」三段写，把 `manifest` 的 changelog 展开成可读条目。

## 八、发版前 checklist

- [ ] `fnos/manifest` 的 `version` 与即将打的 tag 一致
- [ ] `changelog` 已加本次条目，写的是用户能感知的变化
- [ ] 上架飞牛应用中心时：x86 与 ARM 两个签名包都打了，文件名带架构与版本，解包核对过 `platform` 与二进制架构
- [ ] `go test ./...` 与 `go vet ./...` 通过
- [ ] main 推送后 Actions 通过
- [ ] tag 推送后双架构镜像在 **Docker Hub 与 GHCR** 都出现，且 `latest` 已移动
- [ ] Release 已发布，**只有源码、没有任何附件**
- [ ] 飞牛开发者中心上传新包，应用中心能搜到新版本
