# 在飞牛 fnOS 上安装

> 返回 [README](../README.md) · 其他安装方式：[Docker / Compose](install-docker.md)

应用已上架飞牛官方应用中心，搜索「Docker 更新助手」即可安装。装完在飞牛桌面点图标就能用，不用记端口、不用写 compose。

前置条件：设备是飞牛 fnOS，且已经在应用中心装好 Docker。

![飞牛应用中心搜索「Docker 更新助手」](images/fnos-appcenter.png)

## 一、安装

1. 打开飞牛桌面 → **应用中心**，在搜索框输入「Docker 更新助手」。
2. 在搜索结果里点「安装」；已经装过的会显示「打开」。
3. 装好后桌面出现「Docker 更新助手」图标，点开即可。桌面入口走飞牛统一网关（`/app/Autodocker`，需 fnOS ≥ 1.1.3100），用 HTTPS / 域名打开飞牛桌面也能正常加载；也可以直接在浏览器访问 `http://<NAS_IP>:19999`。

安装向导只问两件事：

| 向导项 | 说明 |
| --- | --- |
| 自动巡检间隔 | 默认 1 小时，也可选「关闭定时巡检」只手动扫描 |
| 镜像加速地址 | 可留空。留空时程序先沿用 Docker 守护进程已配的加速器，仍为空则使用内置默认 `docker.1ms.run,docker.1panel.live`；要自己指定就填这里，多个地址用逗号分隔、按顺序回退 |

> **为什么要单独配一次加速。** 本服务查镜像摘要是自己发 HTTP 请求，
> 不会继承 Docker 守护进程 `daemon.json` 里的 `registry-mirrors`；
> 国内直连 `registry-1.docker.io` 基本不通，不配加速就会是一整列「未知」。
> 所以默认值走「显式配置 → 守护进程 → 内置默认」这条链，开箱即用，不必先配。

> **飞书配置不在安装向导里问**，装完打开应用、进「设置」标签页填即可 ——
> 凭什么要用的时候才去申请，而安装那一刻手上未必有。
> 保存后即时生效，连长连接都会自动重建，不需要重启应用。

**首次打开页面会强制设置访问账号和密码**，设置前不显示任何容器信息。
改巡检间隔、调整镜像加速地址（设置页里有「检测注册表连通性」，一键看清每个源通不通），
或以后修改密码，都在应用内的「设置」标签页完成，保存即生效、不用重启。

## 二、运行身份

应用不是以容器方式运行的，而是以飞牛分配的专用低权限用户执行，再通过
`config/privilege` 里的 `join-groups: ["docker"]` 加入 `docker` 组来读写
`/var/run/docker.sock` —— 不需要 root。

## 三、排障

```bash
# 服务日志（卷号 N 视实际安装位置而定）
tail -f /vol{N}/@appdata/Autodocker/autodocker.log

# 运行状态：0 = 运行中，3 = 未运行
/var/apps/Autodocker/cmd/main status; echo $?

# 启动 / 停止
/var/apps/Autodocker/cmd/main start
/var/apps/Autodocker/cmd/main stop
```

看不到容器列表时，先确认 `autodocker` 用户能读 socket：

```bash
sudo -u autodocker test -r /var/run/docker.sock && echo 可读 || echo 不可读
```

不可读就把 `/etc/group` 里 `docker` 组的成员补上，或把 `fnos/config/privilege`
改成 `{"defaults":{"run-as":"root"}}` 后重新打包。

## 四、端口为什么不能改

桌面入口走飞牛统一网关（`/app/Autodocker`，Unix Socket 转发），不再依赖独立端口；
端口 `19999` 仍用于浏览器直连、远程节点 Agent 与外部推送接口，写在两处，改端口必须同步：

- `fnos/manifest` 的 `service_port`
- `fnos/app/bin/run.sh` 里的 `PORT` 默认值

飞牛的桌面入口是静态配置，不像某些平台支持 `${wizard_port}` 变量替换，
所以这里不在安装向导里开放端口设置 —— 否则用户在向导里改了端口，
Web 服务跑在新端口、入口还指着旧端口，页面必然打不开。

服务固定只监听 IPv4（`0.0.0.0:19999`），不监听公网 IPv6，也没有 IPv6 开关。
需要从外网访问时，请走反向代理或隧道，不要直接把端口暴露到公网。

## 五、升级

在应用中心 → 已安装 → 「Docker 更新助手」里点更新即可。升级会保留数据库与配置；
`config.env` 生成后不会被覆盖，**新增的配置项由升级脚本打补丁写入**，不需要卸载重装。
