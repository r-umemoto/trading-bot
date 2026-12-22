# go.mod (Go 1.25) と一致する Go 公式イメージをベースにする
FROM golang:1.25-bookworm

# タイムゾーンを日本時間(JST)に設定（ボット開発における最重要項目）
RUN apt-get update && apt-get install -y tzdata \
    && ln -snf /usr/share/zoneinfo/Asia/Tokyo /etc/localtime \
    && echo "Asia/Tokyo" > /etc/timezone

# コンテナ内の作業ディレクトリ
WORKDIR /app

# 必要なツールがあればここに追加（今回は標準パッケージのみでOK）