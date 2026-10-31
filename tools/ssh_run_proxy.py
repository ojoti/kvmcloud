"""经本地 SOCKS5 代理的 SSH 远程执行（paramiko + PySocks）。

- 凭据仅从环境变量读取：KVM_SSH_HOST / KVM_SSH_PORT / KVM_SSH_USER /
  KVM_SSH_PASS / KVM_SSH_PROXY（形如 socks5h://127.0.0.1:7890）；
- 不经本地 shell；上传模式校验与 ssh_run.py 相同。
用法：python tools/ssh_run_proxy.py "<cmd>" | --put <local> <remote>
"""
import os
import sys

import paramiko
import socks

DOTDOT = ".."


def _reject_dotdot(p: str) -> bool:
    return any(seg == DOTDOT for seg in p.replace("\\", "/").split("/"))


def main() -> int:
    args = sys.argv[1:]
    if not args:
        print("usage: ssh_run_proxy.py <cmd> | --put <local> <remote>", file=sys.stderr)
        return 2
    host = os.environ["KVM_SSH_HOST"]
    port = int(os.environ.get("KVM_SSH_PORT", "22"))
    user = os.environ["KVM_SSH_USER"]
    password = os.environ["KVM_SSH_PASS"]
    proxy = os.environ.get("KVM_SSH_PROXY", "")
    scheme, _, addr = proxy.rpartition("://")
    phost, _, pport = addr.partition(":")
    pport = int(pport or "7890")

    sock = socks.socksocket()
    if scheme in ("socks5", "socks5h"):
        sock.set_proxy(socks.SOCKS5, phost, pport)
    elif scheme in ("http", "https"):
        sock.set_proxy(socks.HTTP, phost, pport)
    else:
        print("KVM_SSH_PROXY must be socks5://host:port", file=sys.stderr)
        return 2
    sock.settimeout(60)
    sock.connect((host, port))

    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    client.connect(host, port=port, username=user, password=password,
                   sock=sock, timeout=45, banner_timeout=45, auth_timeout=45)
    try:
        if args[0] == "--recv":
            # 数据经 stdin 进入远端 cat > path（供被限制 SFTP 通道时的文件传输）
            if len(args) != 2:
                print("--recv needs <remote-path>", file=sys.stderr)
                return 2
            remote = args[1]
            if _reject_dotdot(remote) or not remote.startswith("/"):
                print("remote path must be absolute", file=sys.stderr)
                return 2
            data = sys.stdin.buffer.read()
            chan = client.get_transport().open_session()
            chan.exec_command("cat > " + remote)
            chan.sendall(data)
            chan.shutdown_write()
            code = chan.recv_exit_status()
            print(f"RECV_OK {len(data)} {remote}")
            return code

        if args[0] == "--put":
            if len(args) != 3:
                print("--put needs <local> <remote>", file=sys.stderr)
                return 2
            local, remote = args[1], args[2]
            if _reject_dotdot(local):
                print("local path traversal rejected", file=sys.stderr)
                return 2
            cwd = os.path.abspath(os.getcwd())
            local_abs = os.path.abspath(local)
            if not local_abs.startswith(cwd + os.sep):
                print("local path outside workspace rejected", file=sys.stderr)
                return 2
            if not os.path.isfile(local_abs):
                print("local file not found", file=sys.stderr)
                return 2
            if not remote.startswith("/"):
                print("remote path must be absolute", file=sys.stderr)
                return 2
            sftp = client.open_sftp()
            try:
                sftp.put(local_abs, remote)
            finally:
                sftp.close()
            print(f"UPLOADED {os.path.getsize(local_abs)} {remote}")
            return 0

        cmd = " ".join(args)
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
