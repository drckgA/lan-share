@echo off
chcp 65001 >nul
set GOPROXY=https://mirrors.aliyun.com/goproxy/,direct
go build -o lan-share.exe .
if %errorlevel%==0 (
  echo 编译成功：lan-share.exe
) else (
  echo 编译失败
)
