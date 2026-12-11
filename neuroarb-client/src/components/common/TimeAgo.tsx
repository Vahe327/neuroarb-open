import { useEffect, useState } from 'react';
import { cn } from '@/lib/utils/cn';
import { formatTimeAgo, formatDateTime } from '@/lib/utils/format';
import { Tooltip } from '@/components/ui/Tooltip';

interface TimeAgoProps {
  date: string | Date;
  live?: boolean;
  showTooltip?: boolean;
  className?: string;
}

export function TimeAgo({
  date,
  live = true,
  showTooltip = true,
  className,
}: TimeAgoProps) {
  const [timeAgo, setTimeAgo] = useState(() => formatTimeAgo(date));

  useEffect(() => {
    if (!live) return;

    const interval = setInterval(() => {
      setTimeAgo(formatTimeAgo(date));
    }, 30000);

    return () => clearInterval(interval);
  }, [date, live]);

  const content = (
    <span className={cn('text-gray-500', className)}>{timeAgo}</span>
  );

  if (showTooltip) {
    return (
      <Tooltip content={formatDateTime(date)}>
        {content}
      </Tooltip>
    );
  }

  return content;
}
