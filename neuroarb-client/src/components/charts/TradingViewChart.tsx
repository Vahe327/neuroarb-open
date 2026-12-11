import { useEffect, useRef, memo } from 'react';
import { createChart, ColorType, IChartApi, ISeriesApi, CandlestickData } from 'lightweight-charts';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Skeleton } from '@/components/ui/Skeleton';

interface TradingViewChartProps {
  data: CandlestickData[];
  isLoading?: boolean;
  title?: string;
  height?: number;
}

function TradingViewChartComponent({ data, isLoading, title, height = 400 }: TradingViewChartProps) {
  const chartContainerRef = useRef<HTMLDivElement>(null);
  const chartRef = useRef<IChartApi | null>(null);
  const seriesRef = useRef<ISeriesApi<'Candlestick'> | null>(null);

  useEffect(() => {
    if (!chartContainerRef.current || isLoading) return;

    const chart = createChart(chartContainerRef.current, {
      layout: {
        background: { type: ColorType.Solid, color: 'transparent' },
        textColor: '#8B949E',
        fontFamily: "'JetBrains Mono', monospace",
      },
      grid: {
        vertLines: { color: '#21262D' },
        horzLines: { color: '#21262D' },
      },
      crosshair: {
        mode: 1,
        vertLine: {
          color: '#00D4FF',
          width: 1,
          style: 2,
          labelBackgroundColor: '#00D4FF',
        },
        horzLine: {
          color: '#00D4FF',
          width: 1,
          style: 2,
          labelBackgroundColor: '#00D4FF',
        },
      },
      rightPriceScale: {
        borderColor: '#21262D',
        scaleMargins: {
          top: 0.1,
          bottom: 0.1,
        },
      },
      timeScale: {
        borderColor: '#21262D',
        timeVisible: true,
        secondsVisible: false,
      },
      handleScroll: {
        mouseWheel: true,
        pressedMouseMove: true,
        horzTouchDrag: true,
        vertTouchDrag: true,
      },
      handleScale: {
        axisPressedMouseMove: true,
        mouseWheel: true,
        pinch: true,
      },
    });

    const candlestickSeries = chart.addCandlestickSeries({
      upColor: '#00FFA3',
      downColor: '#FF3B5C',
      borderUpColor: '#00FFA3',
      borderDownColor: '#FF3B5C',
      wickUpColor: '#00FFA3',
      wickDownColor: '#FF3B5C',
    });

    chartRef.current = chart;
    seriesRef.current = candlestickSeries;

    if (data.length > 0) {
      candlestickSeries.setData(data);
      chart.timeScale().fitContent();
    }

    const handleResize = () => {
      if (chartContainerRef.current) {
        chart.applyOptions({
          width: chartContainerRef.current.clientWidth,
          height: height,
        });
      }
    };

    handleResize();
    window.addEventListener('resize', handleResize);

    return () => {
      window.removeEventListener('resize', handleResize);
      chart.remove();
    };
  }, [isLoading, height]);

  useEffect(() => {
    if (seriesRef.current && data.length > 0 && !isLoading) {
      seriesRef.current.setData(data);
      chartRef.current?.timeScale().fitContent();
    }
  }, [data, isLoading]);

  if (isLoading) {
    return (
      <Card>
        {title && (
          <CardHeader>
            <CardTitle>{title}</CardTitle>
          </CardHeader>
        )}
        <div style={{ height }}>
          <Skeleton className="w-full h-full" />
        </div>
      </Card>
    );
  }

  return (
    <Card>
      {title && (
        <CardHeader>
          <CardTitle>{title}</CardTitle>
        </CardHeader>
      )}
      <div ref={chartContainerRef} style={{ height }} />
    </Card>
  );
}

export const TradingViewChart = memo(TradingViewChartComponent);
