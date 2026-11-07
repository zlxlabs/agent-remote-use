-- 结果文件绑定调用（issue #15 网关部分）：files.call_id 记录节点经
-- /v1/node/results?call_id= 上传时定位到的调用行，引用展开只对绑定到
-- 本次调用的结果文件生效；旧行（无绑定）的引用按普通结果原样返回。
ALTER TABLE files ADD COLUMN call_id TEXT NOT NULL DEFAULT '';
