"""分块上传大文件到远端（绕开 paramiko 单次 put 的 EOF）。

用法: python tools/ssh_put_chunked.py <local> <remote> [chunkMB]
按块 base64 追加写入远端，最后校验 sha256。
"""
import base64
import hashlib
import os
import sys

import paramiko


def main() -> int:
    if len(sys.argv) < 3:
        print("usage: ssh_put_chunked.py <local> <remote> [chunkMB]", file=sys.stderr)
        return 2
    local, remote = sys.argv[1], sys.argv[2]
    chunk = int(sys.argv[3]) * 1024 * 1024 if len(sys.argv) > 3 else 4 << 20

    host = os.environ["KVM_SSH_HOST"]
    port = int(os.environ.get("KVM_SSH_PORT", "22"))
    user = os.environ["KVM_SSH_USER"]
    password = os.environ.get("KVM_SSH_PASS", "")
    keyfile = os.environ.get("KVM_SSH_KEY", "")

    with open(local, "rb") as f:
        data = f.read()
    digest = hashlib.sha256(data).hexdigest()
    print(f"local sha256={digest} size={len(data)}")

    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    kwargs = dict(hostname=host, port=port, username=user, timeout=30,
                  allow_agent=False, look_for_keys=False)
    if keyfile and os.path.isfile(keyfile):
        kwargs["key_filename"] = keyfile
    else:
        kwargs["password"] = password
    client.connect(**kwargs)
    try:
        # 先清空目标
        _, out, err = client.exec_command(f"rm -f {remote} && mkdir -p $(dirname {remote})")
        out.channel.recv_exit_status()

        total = len(data)
        sent = 0
        idx = 0
        while sent < total:
            part = data[sent:sent + chunk]
            b64 = base64.b64encode(part).decode()
            # 分多行写，避免单条命令过长
            cmd = f"printf '%s' '{b64}' | base64 -d >> {remote}"
            _, o, e = client.exec_command(cmd, timeout=180)
            rc = o.channel.recv_exit_status()
            if rc != 0:
                print(f"chunk {idx} failed rc={rc}: {e.read().decode()[:200]}", file=sys.stderr)
                return 1
            sent += len(part)
            idx += 1
            print(f"  chunk {idx}: {sent}/{total}", flush=True)

        _, o, _ = client.exec_command(f"sha256sum {remote} | cut -d' ' -f1")
        remote_digest = o.read().decode().strip()
        o.channel.recv_exit_status()
        print(f"remote sha256={remote_digest}")
        if remote_digest != digest:
            print("SHA MISMATCH", file=sys.stderr)
            return 1
        _, o, _ = client.exec_command(f"chmod 0755 {remote} && stat -c %s {remote}")
        print("remote size=" + o.read().decode().strip())
        print("UPLOAD_OK")
        return 0
    finally:
        client.close()


if __name__ == "__main__":
    sys.exit(main())
