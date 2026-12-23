# 本机数据访问入口

现有 8899 的查询示例、数据时效、缺项和运维约束见[已归档的完整手册](archive/baseline-5c652c8/agent-data-guide.md)。先用业务只读接口；`/api/agent/schema`、`/api/agent/query` 是本机维护入口，不是供模型自由调用的生产库连接。不要直接打开运行库。

规划中的模型研究工具与维护接口相互独立，见[数据与计算](product/02-数据与计算.md)。
