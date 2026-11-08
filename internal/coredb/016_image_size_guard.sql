-- 016_image_size_guard.sql — 存量"非正常大小"镜像记录的清理（v1.0.0）。
--
-- 背景：v1.0.0 之前 ConvergeImagePull 只校验 size_bytes > 0，于是镜像源返回的
-- 302/404 错误页（几 KB 的 HTML）也能被登记成 pull_state='available'。这类记录
-- 既不可用于建机，又会让调度器把业务往"有镜像"的节点上排。
--
-- 处理：把明显不可能是有效镜像的记录置为 retired（软删除，保留审计与历史），
-- 而不是直接 DELETE —— 已建机的 volume 记录可能仍引用它。
--
-- 判定保守：只处理"小于 1 MiB"（错误页 / 截断文件 / 空文件）。
-- 不设上限 —— 大镜像是正常需求，不在这里误伤。
-- Agent 侧对应的物理文件由 image.prune 循环清理（internal/agentlib/imageprune.go）。
BEGIN;

UPDATE kvmcloud_core.local_images
   SET pull_state = 'retired',
       error_code = 'abnormal_size',
       updated_at = now()
 WHERE pull_state = 'available'
   AND size_bytes IS NOT NULL
   AND size_bytes < 1048576;

-- 巡检索引：按节点查"疑似异常但仍在池中"的记录（控制台/运维排查用）。
CREATE INDEX IF NOT EXISTS local_images_size_guard
    ON kvmcloud_core.local_images (node_id, size_bytes)
    WHERE pull_state = 'available';

COMMIT;
