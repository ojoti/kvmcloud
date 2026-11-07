-- 011_node_credentials.sql — 节点命令通道凭据（v0.9.6，审计 C-02）。
--
-- 此前 Agent→控制面的 HTTP 通道（命令领取/回报、建机任务、用量上报）仅凭
-- 可枚举的 hostname 识别节点：任何匿名者都能领取含明文 root 口令的
-- vm.reset_password 命令、伪造任务回报。
-- 现在节点 enroll 时以 JOIN_TOKEN 换取每节点唯一的 node secret
-- （明文仅签发时返回一次，库里只存 SHA-256），之后所有 Agent HTTP 请求
-- 必须带 X-Node-ID + X-Node-Secret。
-- 兼容滚动升级：本列为空 = 该节点尚未 enroll，控制面放行并打 WARN；
-- 新版 Agent 启动即自动 enroll，签发后强制校验。
BEGIN;

ALTER TABLE kvmcloud_core.nodes
    ADD COLUMN IF NOT EXISTS node_secret_hash text NOT NULL DEFAULT '';

COMMIT;
