# w2b-cli-help 进度

## 2026-11-09 开工

- 当前阶段：implementing
- 本段结论：根帮助从操作表生成，叶子 `--help` 打用途和参数说明。位置参数改为先消费旗标再取值，避免 `file put --lease L1 ./a.txt` 把 L1 当文件名。
- 关键决策与已否决方案：不引入 cobra。exec 一旦开始收 argv，后面形如 `-la` 的串不再当旗标，以免改变 `exec --lease L ls -la` 的既有行为。
- 下一步唯一动作：补操作表说明、单元测试与真实二进制 e2e，再提交推送。

## 2026-11-09 测试与收尾

- 当前阶段：implementing
- 本段结论：client 包与 `cmd/aru` 帮助/旗标顺序 e2e 已在 Docker golang:1.25 下跑过。根帮助、叶子 `--help`、两种 `file put` 顺序和多余位置参数 `BAD_REQUEST` 都有真实二进制断言。准备提交推送并开 draft PR。
- 关键决策与已否决方案：本机未跑完整 `make lint test`（卡面 ci-standard-v1）。预算增删合计压到硬顶以下，说明文字保持一句，不引入第二套命令表。
- 下一步唯一动作：commit、push、开 draft PR，写 report.md。
