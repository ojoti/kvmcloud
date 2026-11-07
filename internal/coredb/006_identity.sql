-- 006_identity.sql — 控制台用户名密码登录体系（v0.6.0）。
-- 与 004/005 同模式：独立幂等迁移，新装与存量库同路径补建。
-- 设计要点：
--   * principals 表升格为登录主体：username 唯一 + bcrypt password_hash；
--     存量 seed 的 subject='console' 行幂等改名 admin（bootstrap 再补密码）。
--   * 会话存 Redis（kvmcloud:session:v1:<sha256>），零新表；踢出靠
--     kvmcloud:epoch:v1:<principal_id> 纪元计数（改密码即 INCR，旧会话
--     内记录的 epoch 落后即失效）——本文件不含会话存储。
--   * tenant_memberships 为 FORCE RLS 表，登录路径按 principal_id 绑定
--     app.principal_id 会话变量后方可 SELECT（auth_membership_lookup 策略），
--     不放宽租户隔离。
--   * 密码策略：bcrypt cost 12；哈希永不回显、不写审计/日志。
BEGIN;

-- principals：登录列（幂等加列）。
ALTER TABLE kvmcloud_core.principals
    ADD COLUMN IF NOT EXISTS username varchar(64);
ALTER TABLE kvmcloud_core.principals
    ADD COLUMN IF NOT EXISTS password_hash text;
ALTER TABLE kvmcloud_core.principals
    ADD COLUMN IF NOT EXISTS password_updated_at timestamptz;

-- username 唯一（部分唯一索引：NULL 可重复——非登录主体不受影响）。
CREATE UNIQUE INDEX IF NOT EXISTS principals_username_key
    ON kvmcloud_core.principals (username) WHERE username IS NOT NULL;

-- 存量 console 主体幂等改名 admin（bootstrap 用 ADMIN_PASSWORD 补密码）。
UPDATE kvmcloud_core.principals SET username = 'admin'
    WHERE subject = 'console' AND (username IS NULL OR username = '');

-- 登录查询通道：绑定 app.principal_id 后仅可见自己的成员关系行。
-- 角色名单由 ensureMembershipLookupPolicy() 在迁移后按实际连接角色补全
-- （安装器用迁移属主 kvmcloud 直连，而策略原先只列 kvmcloud_core_api）。
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'auth_membership_lookup'
          AND polrelid = 'kvmcloud_core.tenant_memberships'::regclass) THEN
        CREATE POLICY auth_membership_lookup ON kvmcloud_core.tenant_memberships
            FOR SELECT TO kvmcloud_core_api
            USING (principal_id::text = nullif(current_setting('app.principal_id', true), ''));
    END IF;
END
$$;

-- 授权（002 从未授予 principals/memberships）。
GRANT SELECT ON kvmcloud_core.principals TO kvmcloud_core_api;
GRANT UPDATE (username, password_hash, password_updated_at) ON kvmcloud_core.principals TO kvmcloud_core_api;
GRANT INSERT ON kvmcloud_core.principals TO kvmcloud_core_api;
GRANT SELECT ON kvmcloud_core.tenant_memberships TO kvmcloud_core_api;

COMMIT;
