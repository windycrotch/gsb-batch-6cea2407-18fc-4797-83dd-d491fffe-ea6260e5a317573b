# Introduction
This is a real-time PVP online Gomoku matchmaking website. 

Frontend: React.js

Backend Node.js with socket.io

Functions
* Build in chatroom to enable trash talk
* Able to create room and enter specified room
* Mobile responsive

# Demo

![](demo/1.gif)

# Build

To start server
```
yarn install
yarn start
```
To build client
```
cd client && yarn install
yarn start
```

# Reliable Matchmaking (新增)

排队配对的一致性收敛实现（幂等入队、单事务建局+删队+outbox 通知、游标订阅补投、
断链安全、重启恢复）位于 [`matchmaking/`](./matchmaking)，设计与三种故障样例的
覆盖说明见 **[`MATCHMAKING.md`](./MATCHMAKING.md)**。零运行时依赖，可直接本地验证：

```bash
npm test              # node:test 套件，35 个用例（重复入队 / 事务中途失败 / 订阅重连 / 重启）
npm run match:demo    # 自造样例叙事演示，92 条断言
npm run match:e2e     # 真实 HTTP + SSE 回环端到端样例，16 条断言
npm run match:serve   # 启动 HTTP+SSE 验证台 http://localhost:5050（页面可手动入队/订阅/重连）
```

socket.io 传输适配（接入现有 `server.ts` 同款 transport）：`npm run match:serve:socketio`
（需先安装根依赖；`node examples/socketio-smoke.js` 为真实 socket.io 冒烟样例）。
