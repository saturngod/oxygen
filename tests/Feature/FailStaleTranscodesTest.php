<?php

use App\Enums\MediaFileStatus;
use App\Models\MediaFile;
use Illuminate\Foundation\Testing\RefreshDatabase;
use Illuminate\Support\Facades\Redis;

uses(RefreshDatabase::class);

function staleMediaFile(MediaFileStatus $status = MediaFileStatus::Progress, int $minutesAgo = 60): MediaFile
{
    $mediaFile = MediaFile::factory()->create(['status' => $status]);

    MediaFile::query()->whereKey($mediaFile->id)->update(['updated_at' => now()->subMinutes($minutesAgo)]);

    return $mediaFile->refresh();
}

test('it fails stale progress rows that no queue, processing list, or lease knows about', function () {
    $orphan = staleMediaFile();
    $queued = staleMediaFile();
    $claimed = staleMediaFile();
    $leased = staleMediaFile();
    $recent = staleMediaFile(minutesAgo: 5);
    $finished = staleMediaFile(MediaFileStatus::Success);

    $queueKey = config('services.transcode.queue_key');

    Redis::shouldReceive('lrange')->with($queueKey, 0, -1)->andReturn([json_encode(['id' => $queued->id])]);
    Redis::shouldReceive('lrange')->with($queueKey.':processing', 0, -1)->andReturn([json_encode(['id' => $claimed->id]), 'not-json']);
    Redis::shouldReceive('exists')->with($queueKey.':lease:'.$orphan->id)->andReturn(0);
    Redis::shouldReceive('exists')->with($queueKey.':lease:'.$leased->id)->andReturn(1);

    $webhooks = [];
    Redis::shouldReceive('lpush')
        ->once()
        ->withArgs(function (string $key, string $payload) use (&$webhooks): bool {
            $webhooks[] = [$key, json_decode($payload, true)];

            return true;
        })
        ->andReturn(1);

    $this->artisan('transcodes:fail-stale')->assertSuccessful();

    expect($orphan->refresh()->status)->toBe(MediaFileStatus::Failed)
        ->and($queued->refresh()->status)->toBe(MediaFileStatus::Progress)
        ->and($claimed->refresh()->status)->toBe(MediaFileStatus::Progress)
        ->and($leased->refresh()->status)->toBe(MediaFileStatus::Progress)
        ->and($recent->refresh()->status)->toBe(MediaFileStatus::Progress)
        ->and($finished->refresh()->status)->toBe(MediaFileStatus::Success);

    expect($webhooks[0][0])->toBe(config('services.transcode.webhook_queue_key'))
        ->and($webhooks[0][1])->toMatchArray([
            'organization_id' => $orphan->organization_id,
            'event' => 'file_status_changed',
            'status' => 'failed',
        ]);
});

test('it does nothing when there are no stale rows', function () {
    staleMediaFile(minutesAgo: 5);

    Redis::shouldReceive('lrange')->never();
    Redis::shouldReceive('lpush')->never();

    $this->artisan('transcodes:fail-stale')->assertSuccessful();
});

test('it rejects a non-positive minutes option', function () {
    $this->artisan('transcodes:fail-stale', ['--minutes' => 0])->assertFailed();
});
