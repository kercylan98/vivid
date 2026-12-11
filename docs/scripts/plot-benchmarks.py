"""从 public/benchmarks/results.json 生成 WIKI 静态图；需要 Python 与 matplotlib。

运行 python docs/scripts/plot-benchmarks.py，可附加指定数据文件路径。
图片随源码提交，构建 WIKI 无需安装绘图库。
"""

import json
import sys
from pathlib import Path
from statistics import median

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt
from matplotlib.font_manager import FontProperties


plt.rcParams["svg.hashsalt"] = "vivid-benchmarks"
directory = Path(__file__).resolve().parents[1] / "public" / "benchmarks"
source = Path(sys.argv[1]).resolve() if len(sys.argv) > 1 else directory / "results.json"
results = json.loads(source.read_text(encoding="utf-8"))
font_path = Path("C:/Windows/Fonts/msyh.ttc")
font = FontProperties(fname=str(font_path)) if font_path.exists() else FontProperties(
    family=["Noto Sans CJK SC", "DejaVu Sans"]
)

for name, group in results["groups"].items():
    for theme in ("light", "dark"):
        dark = theme == "dark"
        background, text, grid = ("#18181b", "#e4e4e7", "#3f3f46") if dark else (
            "#ffffff", "#27272a", "#e4e4e7"
        )
        color = "#60a5fa" if dark else "#2563eb"
        height = 180 + len(group["cases"]) * 96
        fig, ax = plt.subplots(figsize=(9.6, height / 100), dpi=100)
        fig.patch.set_facecolor(background)
        ax.set_facecolor(background)
        limit = 0
        for row, case in enumerate(group["cases"]):
            samples = case["samples"]
            assert len(samples) == 3 and all(
                len(sample) == 3 and all(value >= 0 for value in sample) for sample in samples
            ), case["benchmark"]
            values = [sample[0] / group["scale"] for sample in samples]
            ax.hlines(row, min(values), max(values), color=color, linewidth=2, alpha=0.6)
            ax.scatter(values, [row - 0.055, row, row + 0.055], color=color, s=22, alpha=0.8)
            ax.scatter([median(values)], [row], marker="D", s=55, color=color,
                       edgecolors=background, linewidths=0.8, label="中位数" if row == 0 else None)
            limit = max(limit, max(values))
        ax.set_yticks(range(len(group["cases"])), [case["label"] for case in group["cases"]],
                      fontproperties=font, color=text, fontsize=11)
        ax.set_ylim(len(group["cases"]) - 0.5, -0.5)
        ax.set_xlim(0, limit * 1.08)
        ax.set_xlabel(group["unit"], color=text, fontsize=10)
        ax.tick_params(axis="both", colors=text, length=0, pad=8)
        ax.grid(axis="x", color=grid, linewidth=0.6)
        ax.set_axisbelow(True)
        for spine in ax.spines.values():
            spine.set_visible(False)
        legend = ax.legend(loc="lower left", bbox_to_anchor=(0, 1.03), ncol=2,
                           frameon=False, prop=font, labelcolor=text)
        fig.subplots_adjust(left=0.24, right=0.96, bottom=0.18, top=0.84)
        target = directory / f"{name}-{theme}.svg"
        fig.savefig(target, metadata={
            "Title": group["title"],
            "Description": "Current benchmark: three samples, min-max range and median diamonds.",
            "Date": None,
        })
        target.write_text("\n".join(line.rstrip() for line in target.read_text(encoding="utf-8").splitlines()) + "\n",
                          encoding="utf-8")
        plt.close(fig)
