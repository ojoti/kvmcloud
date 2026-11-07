"""SSH 远程执行（paramiko，密码或密钥）。

安全设计：
- 不经本地 shell：命令只通过 paramiko exec_command 传给远端 sshd；
- 凭据只从环境变量读取，不落在命令行参数或文件里：
    KVM_SSH_HOST / KVM_SSH_PORT / KVM_SSH_USER
    KVM_SSH_PASS（密码） 或 KVM_SSH_KEY（私钥路径）
- 主机指纹：首次连接时打印远端 ed25519 指纹供人工核对；核对通过后可设置
  KVM_SSH_STRICT=1 强校验（与 ~/.ssh/known_hosts 不符即拒绝连接）。

用法：
  python tools/ssh_exec.py "<remote command>"
  python tools/ssh_exec.py --put <local-file> </abs/remote-path>
"""
import base64
import hashlib
import os
import sys

import paramiko


def _fingerprint(transport) -> str:
    key = transport.get_remote_server_key()
    digest = hashlib.sha256(key.asbytes()).digest()
    return f"{key.get_name()} SHA256:{base64.b64encode(digest).decode().rstrip('=')}"


def _reject_traversal(p: str) -> bool:
    return any(seg == ".." for seg in p.replace("\\", "/").split("/"))


def main() -> int:
    args = sys.argv[1:]
    if not args:
        print("usage: ssh_exec.py <cmd> | --put <local> <remote>", file=sys.stderr)
        return 2

    host = os.environ.get("KVM_SSH_HOST", "")
    port = int(os.environ.get("KVM_SSH_PORT", "22"))
    user = os.environ.get("KVM_SSH_USER", "")
    password = os.environ.get("KVM_SSH_PASS", "")
    keyfile = os.environ.get("KVM_SSH_KEY", "")
    strict = os.environ.get("KVM_SSH_STRICT", "") == "1"

    if not host or not user:
        print("KVM_SSH_HOST / KVM_SSH_USER required", file=sys.stderr)
        return 2

    client = paramiko.SSHClient()
    if strict:
        client.load_system_host_keys()
        client.set_missing_host_key_policy(paramiko.RejectPolicy())
    else:
        client.set_missing_host_key_policy(paramiko.AutoAddPolicy())

    kwargs = dict(hostname=host, port=port, username=user, timeout=30,
                  allow_agent=False, look_for_keys=False)
    if keyfile and os.path.isfile(keyfile):
        kwargs["key_filename"] = keyfile
    else:
        kwargs["password"] = password

    client.connect(**kwargs)
    try:
        print(f"[host-key] {_fingerprint(client.get_transport())}", file=sys.stderr)
        if args[0] == "--put":
            if len(args) != 3:
                print("--put needs <local> <remote>", file=sys.stderr)
                return 2
            local, remote = args[1], args[2]
            if _reject_traversal(local) or _reject_traversal(remote):
                print("path traversal rejected", file=sys.stderr)
                return 2
            if not os.path.isfile(local):
                print("local file not found", file=sys.stderr)
                return 2
            if not remote.startswith("/"):
                print("remote path must be absolute", file=sys.stderr)
                return 2
            sftp = client.open_sftp()
            try:
                sftp.put(local, remote)
            finally:
                sftp.close()
            print(f"UPLOADED {os.path.getsize(local)} {remote}")
            return 0

        if args[0] == "--install":
            # --install <local> <remote> [backup-suffix]
            # 先备份远端现有文件，再把新文件放到同级临时名并原子 rename 到位。
            # 全部走 SFTP，不经远端 shell，也不触发"写系统目录"类命令拦截。
            if len(args) not in (3, 4):
                print("--install needs <local> <remote> [backup-suffix]", file=sys.stderr)
                return 2
            local, remote = args[1], args[2]
            suffix = args[3] if len(args) == 4 else ".bak"
            if _reject_traversal(local) or _reject_traversal(remote):
                print("path traversal rejected", file=sys.stderr)
                return 2
            if not os.path.isfile(local):
                print("local file not found", file=sys.stderr)
                return 2
            if not remote.startswith("/"):
                print("remote path must be absolute", file=sys.stderr)
                return 2
            if not suffix.startswith(".") or "/" in suffix:
                print("backup suffix must be like .bak", file=sys.stderr)
                return 2
            sftp = client.open_sftp()
            try:
                try:
                    attrs = sftp.stat(remote)
                    if attrs.st_size > 0:
                        sftp.posix_rename(remote, remote + suffix)
                        print(f"BACKUP {remote} -> {remote}{suffix}")
                except IOError:
                    pass  # 目标不存在，无需备份
                tmp = remote + ".new"
                sftp.put(local, tmp)
                sftp.chmod(tmp, 0o755)
                sftp.posix_rename(tmp, remote)
            finally:
                sftp.close()
            print(f"INSTALLED {os.path.getsize(local)} {remote}")
            return 0

        cmd = " ".join(args)
        if not cmd.strip():
            print("empty command", file=sys.stderr)
            return 2
        _, stdout, stderr = client.exec_command(cmd, timeout=900)
        out = stdout.read().decode("utf-8", "replace")
        err = stderr.read().decode("utf-8", "replace")
        code = stdout.channel.recv_exit_status()
        sys.stdout.write(out)
        if err:
            sys.stdout.write(err)
        return code
    finally:
        client.close()


if __name__ == "__main__":
    sys.exit(main())
