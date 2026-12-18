import os
import tweepy
import functions_framework
from google.events.cloud import firestore as firestoredata

# X (Twitter) APIの認証
def get_x_client():
    consumer_key = os.environ.get("X_CONSUMER_KEY")
    consumer_secret = os.environ.get("X_CONSUMER_SECRET")
    access_token = os.environ.get("X_ACCESS_TOKEN")
    access_token_secret = os.environ.get("X_ACCESS_TOKEN_SECRET")

    # Tweepy v2 Client (無料アカウントでの投稿にはv2が必須です)
    return tweepy.Client(
        consumer_key=consumer_key,
        consumer_secret=consumer_secret,
        access_token=access_token,
        access_token_secret=access_token_secret
    )

@functions_framework.cloud_event
def post_to_x(cloudevent):
    """GCP第2世代のEventarcトリガーで実行されるCloud Function
    """
    print(f"Event ID: {cloudevent['id']}")
    print(f"Event Type: {cloudevent['type']}")
    
    try:
        # google-events ライブラリを使って、APIアクセスなしで高速にバイナリ(Protobuf)を解読！
        print(f"CloudEvent data type: {type(cloudevent.data)}")
        event_data = firestoredata.DocumentEventData.deserialize(cloudevent.data)
        
        # to_dict でプレーン辞書化を試みる
        event_dict = None
        try:
            if hasattr(event_data, "to_dict"):
                event_dict = event_data.to_dict()
                print("Converted event_data to dict using instance.to_dict()")
            elif hasattr(firestoredata.DocumentEventData, "to_dict"):
                event_dict = firestoredata.DocumentEventData.to_dict(event_data)
                print("Converted event_data to dict using class.to_dict()")
        except Exception as e:
            print(f"Warning: Failed to convert event_data to dict: {e}")

        # 辞書化できた場合は辞書から抽出、できない場合は元のオブジェクトから抽出
        # ※ ドキュメント削除イベント（value がなく old_value のみ存在）の場合は誤爆ツイートを防ぐためスキップする
        daily_report = None
        if event_dict:
            print(f"event_dict keys: {list(event_dict.keys())}")
            if "value" in event_dict and event_dict["value"] and "fields" in event_dict["value"]:
                daily_report = event_dict["value"]["fields"]
                print("Found fields in event_dict['value']")
            elif "old_value" in event_dict and event_dict["old_value"]:
                print("Document was deleted (only old_value present). Skipping tweet.")
                return "Deleted document skipped", 200
            else:
                print("No fields found in event_dict.")
        
        if not daily_report:
            # 従来通りのオブジェクトによるアクセス
            if hasattr(event_data, "value") and event_data.value and event_data.value.fields:
                daily_report = event_data.value.fields
                print("Found fields in event_data.value")
            elif hasattr(event_data, "old_value") and event_data.old_value and event_data.old_value.fields:
                print("Document was deleted (only old_value present). Skipping tweet.")
                return "Deleted document skipped", 200
            else:
                print("No fields found in the document value.")
                return "No fields", 400
    except Exception as e:
        print(f"Failed to deserialize Firestore Eventarc data: {e}")
        return f"Deserialize Error: {e}", 400

    # _pb 属性があるかチェックして生の Protobuf オブジェクトを取得するヘルパー
    def get_pb(obj):
        if hasattr(obj, "_pb"):
            return obj._pb
        return obj

    # Protobufオブジェクトや辞書から値を取り出すための型解決ヘルパー
    def parse_value(value_obj):
        # 1. プレーンな辞書の場合（to_dict が成功した場合など）
        if isinstance(value_obj, dict):
            if 'string_value' in value_obj:
                return value_obj['string_value']
            if 'double_value' in value_obj:
                return value_obj['double_value']
            if 'integer_value' in value_obj:
                return value_obj['integer_value']
            if 'boolean_value' in value_obj:
                return value_obj['boolean_value']
            if 'array_value' in value_obj:
                arr = value_obj['array_value']
                if arr and 'values' in arr:
                    return [parse_value(v) for v in arr['values']]
            if 'map_value' in value_obj:
                m = value_obj['map_value']
                if m and 'fields' in m:
                    return parse_map(m['fields'])
            if 'null_value' in value_obj:
                return None
            if 'timestamp_value' in value_obj:
                return str(value_obj['timestamp_value'])
            return None

        # 2. 生の Protobuf オブジェクトを用いた ListFields() によるパース
        try:
            pb = get_pb(value_obj)
            fields = pb.ListFields()
            if fields:
                for descriptor, val in fields:
                    field_name = descriptor.name
                    if field_name in ('string_value', 'double_value', 'integer_value', 'boolean_value'):
                        return val
                    elif field_name == 'array_value':
                        if val and hasattr(val, 'values'):
                            return [parse_value(v) for v in val.values]
                    elif field_name == 'map_value':
                        if val and hasattr(val, 'fields'):
                            return parse_map(val.fields)
                        return {}
                    elif field_name == 'null_value':
                        return None
                    elif field_name == 'timestamp_value':
                        return str(val)
                    else:
                        return str(val)
        except Exception as e:
            print(f"Warning inside PB ListFields parsing: {e}")

        # 3. 生の Protobuf オブジェクトを用いた which_oneof() によるパース
        try:
            pb = get_pb(value_obj)
            if hasattr(pb, 'which_oneof'):
                val_type = pb.which_oneof('value_type')
                if val_type:
                    val = getattr(pb, val_type)
                    if val_type in ('string_value', 'double_value', 'integer_value', 'boolean_value'):
                        return val
                    elif val_type == 'array_value':
                        if val and hasattr(val, 'values'):
                            return [parse_value(v) for v in val.values]
                    elif val_type == 'map_value':
                        if val and hasattr(val, 'fields'):
                            return parse_map(val.fields)
                        return {}
                    elif val_type == 'null_value':
                        return None
                    elif val_type == 'timestamp_value':
                        return str(val)
                    else:
                        return str(val)
        except Exception as e:
            print(f"Warning inside PB which_oneof parsing: {e}")

        # 4. 万が一上記すべてで取得できない場合の最終フォールバック
        try:
            if hasattr(value_obj, 'string_value') and value_obj.string_value:
                return value_obj.string_value
            if hasattr(value_obj, 'double_value') and value_obj.double_value is not None:
                return value_obj.double_value
            if hasattr(value_obj, 'integer_value') and value_obj.integer_value is not None:
                return value_obj.integer_value
            if hasattr(value_obj, 'boolean_value') and value_obj.boolean_value is not None:
                return value_obj.boolean_value
            if hasattr(value_obj, 'array_value') and value_obj.array_value:
                return [parse_value(v) for v in value_obj.array_value.values]
            if hasattr(value_obj, 'map_value') and value_obj.map_value:
                return parse_map(value_obj.map_value.fields)
        except Exception as e:
            print(f"Warning inside final fallback: {e}")
        return None

    def parse_map(fields_obj):
        if isinstance(fields_obj, dict):
            return {k: parse_value(v) for k, v in fields_obj.items()}
        try:
            return {k: parse_value(v) for k, v in fields_obj.items()}
        except Exception:
            return {}

    try:
        # データを解析
        report_data = parse_map(daily_report)
        print(f"Successfully deserialized report data: {report_data}")
    except Exception as e:
        print(f"Failed to parse fields: {e}")
        return f"Parse Error: {e}", 500

    # Xへの投稿テキストの生成
    try:
        if report_data.get("report_type") == "weekly":
            tweet_text = generate_weekly_tweet(report_data)
            if not tweet_text:
                print("Weekly report has empty tweet_text. Skipping tweet.")
                return "Empty weekly tweet skipped", 200
        else:
            tweet_text = generate_tweet(report_data)
        # Cloud Loggingで改行ごとに分割されないよう、改行をエスケープして1行で出力します
        # (Python 3.11以下のf-string制約を避けるため、外側で置換を行ってから出力します)
        compact_tweet = tweet_text.replace(chr(10), '\\n')
        print(f"Generated tweet (compact): {compact_tweet}")

        # Xに投稿
        client = get_x_client()
        response = client.create_tweet(text=tweet_text)
        print(f"Successfully tweeted! Tweet ID: {response.data['id']}")
    except Exception as e:
        print(f"Error during tweeting: {e}")
        return f"Error: {e}", 500

    return "Successfully tweeted", 200

def _to_float(val, default=0.0):
    if val is None:
        return default
    try:
        return float(val)
    except (TypeError, ValueError):
        return default


def _to_int(val, default=0):
    if val is None:
        return default
    try:
        return int(val)
    except (TypeError, ValueError):
        return default


def _format_signed(val, decimals=2):
    rounded = round(val, decimals)
    if rounded == 0:
        return f"{0.0:.{decimals}f}"
    sign = "+" if rounded > 0 else ""
    return f"{sign}{rounded:.{decimals}f}"


def _x_weighted_length(text):
    """X (Twitter) の文字数ウェイトを計算する（ASCII=1, 非ASCII=2, 上限280）。"""
    return sum(1 if ord(ch) < 128 else 2 for ch in text)


def _truncate_to_x_limit(text, max_weight=270):
    if _x_weighted_length(text) <= max_weight:
        return text
    out = []
    weight = 0
    ellipsis = "..."
    limit = max_weight - len(ellipsis)
    for ch in text:
        w = 1 if ord(ch) < 128 else 2
        if weight + w > limit:
            break
        out.append(ch)
        weight += w
    return "".join(out) + ellipsis


def _format_ratio(val):
    if val >= 99.9:
        return "∞"
    return f"{val:.2f}"


def generate_tweet(daily_report):
    total = daily_report.get("total", {})
    if not isinstance(total, dict):
        total = {}

    total_pnl = _to_float(total.get("total_pnl", 0.0))
    trades = _to_int(total.get("trades", 0))
    wins = _to_int(total.get("wins", 0))
    losses = _to_int(total.get("losses", 0))
    draws = _to_int(total.get("draws", 0))

    sign = "+" if total_pnl >= 0 else ""
    if trades > 0:
        record = f"{trades}戦 {wins}勝{losses}敗"
        if draws > 0:
            record += f"{draws}分"
        header = f"💰本日損益: {sign}{total_pnl:,.0f}円 ({record})"
    else:
        header = f"💰本日損益: {sign}{total_pnl:,.0f}円 (取引なし)"

    lines = [header]

    execution = daily_report.get("execution")
    if isinstance(execution, dict) and (_to_int(execution.get("fills", 0)) > 0 or _to_int(execution.get("completed_trades", 0)) > 0):
        pf = _to_float(execution.get("profit_factor", 0.0))
        rr = _to_float(execution.get("payoff_ratio", 0.0))
        edge_bps = _to_float(execution.get("edge_bps", 0.0))

        slip_med = _to_float(execution.get("slippage_median_bps", 0.0))
        slip_avg = _to_float(execution.get("slippage_avg_bps", 0.0))
        lat_med = _to_float(execution.get("latency_median_ms", 0.0))
        lat_avg = _to_float(execution.get("latency_avg_ms", 0.0))

        lines.append("")
        lines.append("📈エッジ")
        lines.append(
            f"PF {_format_ratio(pf)} / RR {_format_ratio(rr)} / 期待値 {_format_signed(edge_bps, 1)}bps"
        )
        lines.append("")
        lines.append("⚡執行品質")
        lines.append(
            f"スリッページ: 中央値 {_format_signed(slip_med, 2)} / 平均 {_format_signed(slip_avg, 2)}bps"
        )
        lines.append(f"レイテンシ: 中央値 {lat_med:.0f} / 平均 {lat_avg:.0f}ms")

    lines.append("")
    lines.append("#シストレ #自動売買")

    tweet = "\n".join(lines)

    # X (Twitter) の280ウェイト制限を確実にクリアするためのセーフティ（余裕をもって270）
    if _x_weighted_length(tweet) > 270:
        tweet_no_hash = tweet.split("#")[0].strip()
        if _x_weighted_length(tweet_no_hash) <= 270:
            tweet = tweet_no_hash
        else:
            tweet = _truncate_to_x_limit(tweet_no_hash, 270)

    return tweet


def generate_weekly_tweet(weekly_report):
    """週次健全性レポートの tweet_text を検証し、280ウェイト制限内に収めて返す。"""
    raw = weekly_report.get("tweet_text")
    if not isinstance(raw, str):
        return ""
    text = raw.strip()
    if not text:
        return ""
    if _x_weighted_length(text) > 275:
        text = _truncate_to_x_limit(text, 275)
    return text


