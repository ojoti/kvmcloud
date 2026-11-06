-- 004_worker_grants.sql — Agent 命令投递 worker 角色与最小授权（第三部分）。
-- 前置：001/002/003 已应用；以 migration-owner 角色执行，幂等可重复执行。
-- 设计要点：
--   * coreapi 的 Agent 领取/回报端点代表「控制面投递 worker」，不走租户 HTTP
--     角色：kvmcloud_core_api 对 tasks/outbox_events 无 UPDATE 权限，回报推进
--     任务状态需要专用角色，与镜像 worker（003）同款最小授权模型。
--   * 授权仅限：outbox_events 的领取（lease/attempt 推进 + 回报置 published）
--     与 tasks 的状态推进（state/progress/error_code/updated_at）；不授予
--     INSERT/DELETE——任务与事件只能由租户面 HTTP 角色产生。
--   * 租户隔离：001 的 tenant_isolation 策略按 app.tenant_id 过滤，而命令领取
--     天然跨租户（一台节点服务多租户）。为 worker 角色单列 TO 策略（策略间
--     OR 语义），仅该角色可跨租户读写这两张表的授权列；永不授予租户 HTTP
--     登录此角色成员身份（002_roles.sql 教义）。
BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'kvmcloud_core_command_worker') THEN
        CREATE ROLE kvmcloud_core_command_worker NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
    END IF;
END
$$;

GRANT USAGE ON SCHEMA kvmcloud_core TO kvmcloud_core_command_worker;
GRANT SELECT ON kvmcloud_core.nodes, kvmcloud_core.vms,
    kvmcloud_core.local_images, kvmcloud_core.remote_images, kvmcloud_core.image_sources
    TO kvmcloud_core_command_worker;
GRANT SELECT, UPDATE (published_at, next_attempt_at, lease_owner, lease_until, attempts)
    ON kvmcloud_core.outbox_events TO kvmcloud_core_command_worker;
GRANT SELECT, UPDATE (state, progress, error_code, updated_at)
    ON kvmcloud_core.tasks TO kvmcloud_core_command_worker;

-- worker 角色的跨租户策略（仅这两张投递表；FOR ALL 覆盖 SELECT/UPDATE，
-- INSERT/DELETE 仍被列级 GRANT 拒绝）。CREATE POLICY 无 IF NOT EXISTS：
-- 以 pg_policy 探测保证幂等（本文件声明可重复执行）。
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'command_worker_delivery'
          AND polrelid = 'kvmcloud_core.outbox_events'::regclass) THEN
        CREATE POLICY command_worker_delivery ON kvmcloud_core.outbox_events
            FOR ALL TO kvmcloud_core_command_worker USING (true) WITH CHECK (true);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'command_worker_delivery'
          AND polrelid = 'kvmcloud_core.tasks'::regclass) THEN
        CREATE POLICY command_worker_delivery ON kvmcloud_core.tasks
            FOR ALL TO kvmcloud_core_command_worker USING (true) WITH CHECK (true);
    END IF;
END
$$;

COMMIT;
