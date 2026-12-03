<?php

namespace App\Console\Commands;

use App\Enums\MediaFileStatus;
use App\Models\MediaFile;
use Illuminate\Console\Attributes\Description;
use Illuminate\Console\Attributes\Signature;
use Illuminate\Console\Command;
use Illuminate\Support\Facades\Redis;

/**
 * Backstop for media files left in `progress` with no job anywhere (for
 * example after Redis lost data). The Go worker requeues jobs from dead
 * workers itself; this only fails rows that no queue, processing list, or
 * live worker lease still knows about, so users can delete or re-upload them.
 */
#[Signature('transcodes:fail-stale {--minutes=30 : Minimum minutes since the last progress update}')]
#[Description('Mark media files stuck in progress with no live transcode job as failed')]
class FailStaleTranscodesCommand extends Command
{
    public function handle(): int
    {
        $minutes = (int) $this->option('minutes');

        if ($minutes < 1) {
            $this->error('The --minutes option must be a positive integer.');

            return self::FAILURE;
        }

        $queueKey = (string) config('services.transcode.queue_key');
        $webhookQueueKey = (string) config('services.transcode.webhook_queue_key');

        $candidates = MediaFile::query()
            ->where('status', MediaFileStatus::Progress)
            ->where('updated_at', '<', now()->subMinutes($minutes))
            ->get();

        if ($candidates->isEmpty()) {
            $this->info('No stale transcodes.');

            return self::SUCCESS;
        }

        $knownJobIds = $this->jobIdsInLists([$queueKey, $queueKey.':processing']);
        $failed = 0;

        foreach ($candidates as $mediaFile) {
            if (isset($knownJobIds[$mediaFile->id]) || Redis::exists($queueKey.':lease:'.$mediaFile->id)) {
                continue;
            }

            $updated = MediaFile::query()
                ->whereKey($mediaFile->id)
                ->where('status', MediaFileStatus::Progress)
                ->update(['status' => MediaFileStatus::Failed, 'updated_at' => now()]);

            if ($updated === 0) {
                continue;
            }

            $failed++;

            Redis::lpush($webhookQueueKey, json_encode([
                'organization_id' => $mediaFile->organization_id,
                'event' => 'file_status_changed',
                'title' => $mediaFile->title,
                'file_name' => $mediaFile->file_name ?? '',
                'status' => MediaFileStatus::Failed->value,
                'tags' => $mediaFile->tags ?? [],
            ]));

            $this->warn("Marked media file [{$mediaFile->id}] as failed: no transcode job found.");
        }

        $this->info("Failed {$failed} stale transcode(s).");

        return self::SUCCESS;
    }

    /**
     * @param  array<int, string>  $listKeys
     * @return array<string, true>
     */
    private function jobIdsInLists(array $listKeys): array
    {
        $ids = [];

        foreach ($listKeys as $listKey) {
            foreach ((array) Redis::lrange($listKey, 0, -1) as $raw) {
                $id = json_decode((string) $raw, true)['id'] ?? null;

                if (is_string($id)) {
                    $ids[$id] = true;
                }
            }
        }

        return $ids;
    }
}
