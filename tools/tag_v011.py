"""提交 install.sh 版本号变更并打 v0.1.1 tag 推送。"""
import subprocess


def git(*args: str) -> str:
    r = subprocess.run(["git", *args], shell=False, check=True, capture_output=True, text=True)
    return r.stdout


def main() -> None:
    git("add", "install.sh")
    git("commit", "-m", "chore(release): install.sh default VERSION -> v0.1.1")
    git("tag", "-a", "v0.1.1", "-m", "kvmcloud v0.1.1: VPS collection fixes")
    git("push", "origin", "main", "v0.1.1")
    print(git("log", "--oneline", "-2"))
    print("TAG_PUSHED")


if __name__ == "__main__":
    main()
