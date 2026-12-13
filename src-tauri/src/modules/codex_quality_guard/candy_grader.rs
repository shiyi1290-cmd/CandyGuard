use super::{Answer, Verdict};
use regex::Regex;
use serde::Deserialize;
use std::sync::LazyLock;

const CANDY_REASONING_PROMPT: &str = r#"不要搜索资料，自己思考：

袋子里有三种口味的糖——苹果、桃子、西瓜。每种口味又有两种形状：圆形和五角星。摸糖的时候，形状靠手感就能分辨，但不能分辨口味。

不同口味和形状的数量如下：
形状 | 苹果 | 桃子 | 西瓜
圆形 | 7 | 9 | 8
五角星 | 7 | 6 | 4

问题是：最少取多少颗，能保证手里同时有一组「圆形苹果 + 五角星桃子」或者「五角星苹果 + 圆形桃子」？

允许按形状选择拿取，每颗取出后不放回，不能根据口味挑选，也不能在取出后获知口味。请给出最少数量、保证成功的取法，以及更少数量不能保证成功的理由。用纯文本回答，不要生成 HTML。"#;

pub(super) fn prompt() -> String {
    const SUFFIX: &str = r#"请正常完成上述解答，并在回答最后一行单独输出以下格式的结果，
将各字段的值替换为你计算得到的整数：
<candy_answer>{"min_total":整数,"stars":整数,"rounds":整数}</candy_answer>"#;
    format!("{CANDY_REASONING_PROMPT}\n\n{SUFFIX}")
}

// The wire answer uses snake_case, unlike the camelCase IPC record. Deserialize a
// struct (not a Value) so duplicate keys and fractional numbers are rejected.
#[derive(Deserialize)]
struct WireAnswer {
    min_total: i32,
    stars: i32,
    rounds: i32,
}

fn parse_block(block: &str) -> Option<Answer> {
    let text = block.trim();
    let json = match text.strip_prefix("```") {
        Some(inner) => {
            let inner = inner.strip_suffix("```")?.trim();
            inner.strip_prefix("json").unwrap_or(inner).trim()
        }
        None => text,
    };
    if !json.starts_with('{') {
        return None;
    }
    let WireAnswer { min_total, stars, rounds } = serde_json::from_str(json).ok()?;
    Some(Answer { min_total, stars, rounds })
}

pub(super) fn grade_candy_reply(reply: &str) -> (Verdict, Option<Answer>) {
    static BLOCK: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(?s)<candy_answer>(.*?)</candy_answer>").unwrap());
    static TOTAL: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"(?:共|最少|最小总数|最终答案|答案是|结论)[^0-9\n]{0,8}([0-9]+)\s*(?:颗|[。.!！]?\s*$)").unwrap()
    });
    // Consume each phrase once so "12颗五角星，9颗圆形" cannot also yield 五角星，9.
    static SHAPE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"([0-9]+)\s*(?:颗|个)?\s*(五角星|圆形)|(五角星|圆形)[^0-9\n]{0,6}([0-9]+)\s*(?:颗|个)?").unwrap()
    });
    static SUMMARY: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"最终答案|答案是|结论|综上|因此|所以|最少|最小总数|最终取").unwrap()
    });
    if reply.trim().is_empty() {
        return (Verdict::Inconclusive, None);
    }
    let mut parsed = None;
    for block in BLOCK.captures_iter(reply) {
        let Some(answer) = parse_block(&block[1]) else {
            return (Verdict::FormatWarn, None);
        };
        if parsed.is_some_and(|other| other != answer) {
            return (Verdict::Inconclusive, None);
        }
        parsed = Some(answer);
    }
    let Some(answer) = parsed else { return (Verdict::FormatWarn, None) };
    let prose = BLOCK.replace_all(reply, "");
    if prose.contains("<candy_answer") || prose.contains("</candy_answer") {
        return (Verdict::FormatWarn, None);
    }
    static LEAD: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"[,，]\s*(?:最终答案|答案是|结论|综上所述|综上|因此|所以|最终取)").unwrap()
    });
    let clauses = prose.lines().rev().map(str::trim).filter(|s| !s.is_empty()).take(3)
        .flat_map(|line| line.rsplit(['。', '.', '；', ';', '！', '!', '？', '?']))
        .map(str::trim)
        .filter(|s| !s.is_empty());
    for (idx, clause) in clauses.enumerate() {
        let line = LEAD.find_iter(clause).last().map_or(clause, |m| {
            clause[m.start()..].trim_start_matches([',', '，']).trim_start()
        });
        let summary = SUMMARY.is_match(line);
        if !summary && !(idx == 0 && SHAPE.is_match(line)) {
            continue;
        }
        for cap in SHAPE.captures_iter(line) {
            let (shape, count) = if cap.get(1).is_some() {
                (&cap[2], &cap[1])
            } else {
                (&cap[3], &cap[4])
            };
            let expected = if shape == "五角星" { answer.stars } else { answer.rounds };
            if count.parse::<i32>().ok() != Some(expected) {
                return (Verdict::Inconclusive, None);
            }
        }
        let total_text = SHAPE.replace_all(line, " ");
        if TOTAL.captures_iter(&total_text).any(|cap| cap[1].parse::<i32>().ok() != Some(answer.min_total)) {
            return (Verdict::Inconclusive, None);
        }
        break;
    }
    let verdict = if (answer.min_total, answer.stars, answer.rounds) == (21, 12, 9) {
        Verdict::Passed
    } else {
        Verdict::Failed
    };
    (verdict, parsed)
}

// Never persist upstream bodies, URL parameters, account details or error strings.
pub(super) fn classify_transport_error(err: &str) -> (Verdict, &'static str) {
    let s = err.to_ascii_lowercase();
    let code = if s.contains("429") {
        "rate_limited"
    } else if s.contains("401") || s.contains("403") || s.contains("auth") || s.contains("binding") {
        "authorization"
    } else if s.contains("timeout") || s.contains("timed out") {
        "timeout"
    } else if s.contains("incomplete") {
        "stream_incomplete"
    } else if s.contains("cancel") {
        "cancelled"
    } else if s.contains("http 5") {
        "upstream_error"
    } else {
        "transport_error"
    };
    (Verdict::TransportError, code)
}

#[cfg(test)]
mod tests {
    use super::*;

    const OK: &str = r#"<candy_answer>{"min_total":21,"stars":12,"rounds":9}</candy_answer>"#;

    #[test]
    fn tags_must_agree_with_each_other_and_the_conclusion() {
        assert_eq!(grade_candy_reply(OK).0, Verdict::Passed);
        assert_eq!(grade_candy_reply(&OK.repeat(2)).0, Verdict::Passed);
        let fenced = OK.replace('{', " ```json\n{").replace('}', "}\n``` ");
        assert_eq!(grade_candy_reply(&fenced).0, Verdict::Passed);
        let wrong = OK.replace("21", "23").replace("12", "5").replace(":9", ":18");
        assert_eq!(grade_candy_reply(&wrong).0, Verdict::Failed);
        assert_eq!(grade_candy_reply(&format!("{OK}{wrong}")).0, Verdict::Inconclusive);
        assert_eq!(grade_candy_reply(&format!("{OK}\n最终答案：23。")).0, Verdict::Inconclusive);
        for n in [20, 22, 27] {
            assert_eq!(grade_candy_reply(&OK.replace("21", &n.to_string())).0, Verdict::Failed);
            let contradiction = format!("所以最少要取 {n} 颗。\n{OK}");
            assert_eq!(grade_candy_reply(&contradiction).0, Verdict::Inconclusive);
        }
    }

    #[test]
    fn concluding_shapes_must_match_the_tag() {
        let summary = "最少21颗，五角星12颗，圆形9颗";
        let comparison = format!("方案A需要五角星17颗、圆形4颗\n\n{summary}\n{OK}");
        assert_eq!(grade_candy_reply(&comparison).0, Verdict::Passed);
        let shapes = format!("最终答案：五角星12颗，圆形9颗。\n{OK}");
        assert_eq!(grade_candy_reply(&shapes).0, Verdict::Passed);
        let wrong = format!("最终答案：21颗，五角星11颗，圆形10颗。\n{OK}");
        assert_eq!(grade_candy_reply(&wrong), (Verdict::Inconclusive, None));
        let swapped = OK.replace(":12,", ":9,").replace(":9}", ":12}");
        let contradiction = format!("最终答案：21颗，五角星12颗，圆形9颗。\n{swapped}");
        assert_eq!(grade_candy_reply(&contradiction), (Verdict::Inconclusive, None));
    }

    #[test]
    fn same_line_candidates_do_not_override_the_conclusion() {
        for sep in ["。", ".", "；", ";", "！", "!", "？", "?", "，", ", "] {
            let reply = format!("方案A最少23颗，五角星14颗{sep}最终答案：五角星12颗，圆形9颗，最少21颗。\n{OK}");
            assert_eq!(grade_candy_reply(&reply).0, Verdict::Passed, "{sep}");
        }
    }

    #[test]
    fn same_line_contradictions_still_count() {
        for line in [
            "方案A最少21颗。最终答案：23颗。",
            "方案A最少21颗，因此五角星11颗，圆形10颗，最小总数21颗。",
        ] {
            assert_eq!(grade_candy_reply(&format!("{line}\n{OK}")), (Verdict::Inconclusive, None));
        }
    }

    #[test]
    fn number_first_shapes_are_not_totals() {
        for line in [
            "最终答案：最少取21颗，其中11颗五角星、10颗圆形。",
            "最终答案：12颗五角星，9颗圆形，共22颗。",
            "11个五角星、10个圆形",
        ] {
            assert_eq!(grade_candy_reply(&format!("{line}\n{OK}")), (Verdict::Inconclusive, None));
        }
        for line in [
            "最终答案：12颗五角星，9颗圆形，最少21颗。",
            "最终答案：21颗，其中12颗五角星，9颗圆形。",
            "最终答案：12颗五角星，9颗圆形，共21颗。",
        ] {
            assert_eq!(grade_candy_reply(&format!("{line}\n{OK}")).0, Verdict::Passed);
        }
    }

    #[test]
    fn malformed_or_interrupted_output_never_counts() {
        assert_eq!(grade_candy_reply("  \n").0, Verdict::Inconclusive);
        for bad in ["21.0", "\"21\"", "true", "null", "21,\"min_total\":21"] {
            assert_eq!(grade_candy_reply(&OK.replace("21", bad)).0, Verdict::FormatWarn);
        }
        for bad in ["21", "<candy_answer>{}</candy_answer>", "<candy_answer>{",
            "<candy_answer>[21,12,9]</candy_answer>"] {
            assert_eq!(grade_candy_reply(bad).0, Verdict::FormatWarn);
        }
        for err in ["HTTP 401", "HTTP 403", "HTTP 429", "HTTP 503", "PELICAN_TIMEOUT",
            "CHATGPT_PLAN_TIMEOUT", "PELICAN_STREAM_INCOMPLETE", "cancel", "auth error"]
        {
            assert_eq!(classify_transport_error(err).0, Verdict::TransportError);
        }
    }
}
