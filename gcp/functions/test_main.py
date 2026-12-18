import sys
import types
import unittest
from pathlib import Path

# テスト環境で外部依存 (tweepy / functions_framework / google.events) が未導入でも
# generate_tweet の単体テストを実行できるように最小スタブを差し込む
if "tweepy" not in sys.modules:
    sys.modules["tweepy"] = types.ModuleType("tweepy")
if "functions_framework" not in sys.modules:
    ff = types.ModuleType("functions_framework")
    ff.cloud_event = lambda fn: fn
    ff.http = lambda fn: fn
    sys.modules["functions_framework"] = ff
if "google.events.cloud" not in sys.modules:
    google_mod = types.ModuleType("google")
    events_mod = types.ModuleType("google.events")
    cloud_mod = types.ModuleType("google.events.cloud")
    cloud_mod.firestore = types.ModuleType("firestore")
    sys.modules.setdefault("google", google_mod)
    sys.modules.setdefault("google.events", events_mod)
    sys.modules["google.events.cloud"] = cloud_mod

sys.path.insert(0, str(Path(__file__).resolve().parent))
import main  # noqa: E402


class TestGenerateTweet(unittest.TestCase):
    def test_full_report_with_execution_metrics(self):
        report = {
            "date": "2026-12-07",
            "total": {
                "trades": 15,
                "wins": 7,
                "losses": 8,
                "draws": 0,
                "total_pnl": 10650.0,
            },
            "strats": [
                {"name": "stage_action_long", "total_pnl": 10650.0},
            ],
            "execution": {
                "fills": 15,
                "completed_trades": 15,
                "slippage_median_bps": 0.0,
                "slippage_avg_bps": 1.68,
                "latency_median_ms": 146.0,
                "latency_avg_ms": 154.0,
                "profit_factor": 2.22,
                "payoff_ratio": 2.54,
                "edge_bps": 14.5,
                "avg_pnl": 710.0,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +10,650円 (15戦 7勝8敗)", tweet)
        self.assertIn("PF 2.22 / RR 2.54 / 期待値 +14.5bps", tweet)
        self.assertIn("スリッページ: 中央値 0.00 / 平均 +1.68bps", tweet)
        self.assertIn("レイテンシ: 中央値 146 / 平均 154ms", tweet)
        self.assertIn("#シストレ #自動売買", tweet)
        # 戦略別損益が含まれないこと
        self.assertNotIn("stage_action_long", tweet)
        self.assertNotIn("ベスト", tweet)

    def test_negative_pnl_with_draws_and_infinite_ratio(self):
        report = {
            "total": {
                "trades": 21,
                "wins": 9,
                "losses": 11,
                "draws": 1,
                "total_pnl": -3700.0,
            },
            "execution": {
                "fills": 21,
                "completed_trades": 21,
                "slippage_median_bps": 0.0,
                "slippage_avg_bps": -0.71,
                "latency_median_ms": 72.0,
                "latency_avg_ms": 108.0,
                "profit_factor": 99.99,
                "payoff_ratio": 99.99,
                "edge_bps": -3.9,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: -3,700円 (21戦 9勝11敗1分)", tweet)
        self.assertIn("PF ∞ / RR ∞ / 期待値 -3.9bps", tweet)
        self.assertIn("スリッページ: 中央値 0.00 / 平均 -0.71bps", tweet)

    def test_no_trades_fallback(self):
        report = {
            "total": {
                "trades": 0,
                "wins": 0,
                "losses": 0,
                "draws": 0,
                "total_pnl": 0.0,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +0円 (取引なし)", tweet)
        self.assertNotIn("📈エッジ", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_missing_execution_fallback(self):
        report = {
            "total": {
                "trades": 5,
                "wins": 3,
                "losses": 2,
                "draws": 0,
                "total_pnl": 4200.0,
            },
            "strats": [{"name": "stage_action_long", "total_pnl": 4200.0}],
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +4,200円 (5戦 3勝2敗)", tweet)
        self.assertNotIn("stage_action_long", tweet)
        self.assertNotIn("📈エッジ", tweet)

    def test_weekly_report_tweet(self):
        report = {
            "report_type": "weekly",
            "week_id": "2026-W51",
            "tweet_text": "📊週次健全性チェック (12/14〜12/18)\n週間損益: +12,350円\n執行品質: スリップ 0.0bps / 遅延 120ms\n異常なし✅\n\n#シストレ #自動売買",
        }
        tweet = main.generate_weekly_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 275)
        self.assertIn("週次健全性チェック", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_weekly_report_truncates_over_limit(self):
        report = {
            "report_type": "weekly",
            "week_id": "2026-W51",
            "tweet_text": "あ" * 200,
        }
        tweet = main.generate_weekly_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 275)
        self.assertTrue(tweet.endswith("..."))

    def test_weekly_report_empty_returns_empty(self):
        self.assertEqual(main.generate_weekly_tweet({"report_type": "weekly", "tweet_text": "   "}), "")

    def test_resolve_target_week_saturday(self):
        import datetime
        week_id, start, end = main.resolve_target_week(datetime.date(2026, 12, 19))
        self.assertEqual(week_id, "2026-W51")
        self.assertEqual(start, datetime.date(2026, 12, 14))
        self.assertEqual(end, datetime.date(2026, 12, 18))

    def test_aggregate_weekly_health_healthy(self):
        import datetime
        week_reps = [
            {
                "date": "2026-12-16",
                "total": {"trades": 8, "wins": 1, "losses": 7, "draws": 0, "total_pnl": -9500.0},
                "execution": {"fills": 8, "completed_trades": 8, "edge_bps": -15.0, "slippage_median_bps": 0.0, "latency_median_ms": 120.0},
            },
            {
                "date": "2026-12-17",
                "total": {"trades": 7, "wins": 3, "losses": 3, "draws": 1, "total_pnl": 2350.0},
                "execution": {"fills": 7, "completed_trades": 7, "edge_bps": 10.0, "slippage_median_bps": 0.5, "latency_median_ms": 140.0},
            },
        ]
        month_reps = week_reps + [
            {"date": "2026-12-10", "total": {"trades": 6, "wins": 5, "losses": 1, "draws": 0, "total_pnl": 16000.0}},
        ]
        summary, tweet = main.aggregate_weekly_health(
            week_reps, month_reps, "2026-W51", datetime.date(2026, 12, 14), datetime.date(2026, 12, 18)
        )
        self.assertEqual(summary["status"], "HEALTHY")
        self.assertEqual(summary["weekly_pnl"], -7150.0)
        self.assertEqual(summary["monthly_pnl"], 8850.0)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("📊週次BOT健全性チェック (12/14〜12/18)", tweet)
        self.assertIn("週間損益: -7,150円 (15戦 4勝10敗1分)", tweet)
        self.assertIn("12月累計: +8,850円 (3営業日)", tweet)
        self.assertIn("異常なし✅", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_aggregate_weekly_health_warning_on_high_slippage(self):
        import datetime
        week_reps = [
            {
                "date": "2026-12-17",
                "total": {"trades": 5, "wins": 2, "losses": 3, "draws": 0, "total_pnl": -1000.0},
                "execution": {"fills": 5, "completed_trades": 5, "edge_bps": -5.0, "slippage_median_bps": 8.5, "latency_median_ms": 450.0},
            },
        ]
        summary, tweet = main.aggregate_weekly_health(
            week_reps, week_reps, "2026-W51", datetime.date(2026, 12, 14), datetime.date(2026, 12, 18)
        )
        self.assertEqual(summary["status"], "WARNING")
        self.assertIn("スリッページ悪化注意", tweet)
        self.assertIn("レイテンシ遅延注意", tweet)


if __name__ == "__main__":
    unittest.main()
