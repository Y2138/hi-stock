export interface PathPoint { at: string; price: number }
type Level = { low: number; high: number; kind: string };

export function chartDay(report: {kind:string; target_date:string; for_date:string|null}, clock: {date:string; minutes:number}) {
  const day = report.for_date;
  if (!day) return null;
  if (day > clock.date || (day === clock.date && clock.minutes < 570)) {
    return report.kind === 'postclose' && report.target_date < day && report.target_date <= clock.date
      ? report.target_date : null;
  }
  return day;
}

export function referenceLevels(fact?: {high:number|null; low:number|null; close:number|null}, intraday=false): Level[] {
  if (!fact) return [];
  const rows: [string,number|null][] = [['基准高点',fact.high],[intraday?'当时价':'基准收盘',fact.close],['基准低点',fact.low]];
  return rows.flatMap(([kind,price]) => price != null && Number.isFinite(price) && price > 0
    ? [{kind,low:price,high:price}] : []);
}

export function marketPath(segments: PathPoint[][], levels: Level[] = [], full = false) {
  const prices = segments.flat().map(p => p.price);
  if (!prices.length) return;
  if (full) prices.push(...levels.flatMap(l => [l.low, l.high]));
  const min = Math.min(...prices), max = Math.max(...prices);
  const pad = Math.max((max - min) * 0.12, 0.02);
  const bottom = min - pad, top = max + pad;
  const y = (price: number) => 100 * (top - price) / (top - bottom);
  const paths = segments.map(segment => segment.map(p => {
    const [h=0, m=0] = p.at.split(':').map(Number);
    const t = h * 60 + m;
    const x = t >= 780 ? t - 660 : Math.min(120, t - 570);
    return {...p, x, y:y(p.price)};
  }));
  const bands = levels.filter(l => l.high >= bottom && l.low <= top).map(l => ({
    ...l, top: Math.max(0, y(l.high)), bottom: Math.min(100, y(l.low)),
  }));
  return {
    points: paths.flat(), bands,
    above: levels.filter(l => l.low > top).sort((a,b) => a.low-b.low),
    below: levels.filter(l => l.high < bottom).sort((a,b) => b.high-a.high),
    ticks: [0, 25, 50, 75, 100].map(pos => ({pos, price: top - (top-bottom)*pos/100})),
    lines: paths.filter(p => p.length > 1).map(path => path.map((p,i) => `${i?'L':'M'}${p.x},${p.y}`).join(' ')),
  };
}
