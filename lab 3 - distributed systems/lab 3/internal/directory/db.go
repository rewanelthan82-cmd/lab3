package directory

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// VolumeRecord maps a logical Haystack volume to its physical Store node URL.
type VolumeRecord struct {
	ID               int    `bson:"_id" json:"-"`
	VolumeID         int    `bson:"volume_id" json:"volume_id"`
	StoreURL         string `bson:"store_url" json:"store_url"`
	StoreNode        string `bson:"store_node" json:"store_node"`
	WriteEnabled     bool   `bson:"write_enabled" json:"write_enabled"`
	MaxSizeBytes     int64  `bson:"max_size_bytes" json:"max_size_bytes"`
	CurrentSizeBytes int64  `bson:"current_size_bytes" json:"current_size_bytes"`
	PhotoCount       int64  `bson:"photo_count" json:"photo_count"`
	CreatedAt        string `bson:"created_at" json:"created_at"`
}

// PhotoRecord holds directory metadata for an uploaded photo.
type PhotoRecord struct {
	ID           uint64 `bson:"_id" json:"-"`
	PhotoID      uint64 `bson:"photo_id" json:"photo_id"`
	Cookie       uint64 `bson:"cookie" json:"cookie"`
	VolumeID     int    `bson:"volume_id" json:"volume_id"`
	Filename     string `bson:"filename" json:"filename"`
	ContentType  string `bson:"content_type" json:"content_type"`
	SizeBytes    int64  `bson:"size_bytes" json:"size_bytes"`
	NeedleOffset int64  `bson:"needle_offset" json:"needle_offset"`
	StoreURL     string `bson:"store_url" json:"store_url"`
	StoreNode    string `bson:"store_node" json:"store_node"`
	Deleted      bool   `bson:"deleted" json:"deleted"`
	CreatedAt    string `bson:"created_at" json:"created_at"`
	DeletedAt    string `bson:"deleted_at,omitempty" json:"deleted_at,omitempty"`
}

// DB manages the MongoDB directory database.
type DB struct {
	cfg      Config
	client   *mongo.Client
	db       *mongo.Database
	volumes  *mongo.Collection
	photos   *mongo.Collection
	counters *mongo.Collection
	rrMu     sync.Mutex
	rrIdx    int
}

func ConnectDB(ctx context.Context, cfg Config) (*DB, error) {
	clientOpts := options.Client().
		ApplyURI(cfg.MongoURI).
		SetServerSelectionTimeout(4 * time.Second)
	client, err := mongo.Connect(ctx, clientOpts)
	if err != nil {
		return nil, fmt.Errorf("mongo connect: %w", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("mongo ping: %w", err)
	}

	mdb := client.Database(cfg.MongoDB)
	d := &DB{
		cfg:      cfg,
		client:   client,
		db:       mdb,
		volumes:  mdb.Collection("volumes"),
		photos:   mdb.Collection("photos"),
		counters: mdb.Collection("counters"),
	}
	if err := d.initialize(ctx); err != nil {
		_ = client.Disconnect(ctx)
		return nil, err
	}
	return d, nil
}

func (d *DB) initialize(ctx context.Context) error {
	_, err := d.photos.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "deleted", Value: 1}, {Key: "created_at", Value: -1}}},
		{Keys: bson.D{{Key: "volume_id", Value: 1}}},
	})
	if err != nil {
		return fmt.Errorf("create photo indexes: %w", err)
	}

	_, err = d.volumes.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "write_enabled", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("create volume index: %w", err)
	}

	// Seed atomic photo_id sequence starting at 100000 (first photo gets 100001)
	_, err = d.counters.UpdateOne(
		ctx,
		bson.M{"_id": "photo_id"},
		bson.M{"$setOnInsert": bson.M{"seq": int64(100000)}},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("seed counter: %w", err)
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, vid := range d.cfg.DefaultVolumeIDs {
		var existing VolumeRecord
		findErr := d.volumes.FindOne(ctx, bson.M{"_id": vid}).Decode(&existing)
		if errors.Is(findErr, mongo.ErrNoDocuments) {
			rec := VolumeRecord{
				ID:               vid,
				VolumeID:         vid,
				StoreURL:         d.cfg.StoreURL,
				StoreNode:        d.cfg.StoreNodeName,
				WriteEnabled:     true,
				MaxSizeBytes:     d.cfg.VolumeMaxSizeBytes,
				CurrentSizeBytes: 0,
				PhotoCount:       0,
				CreatedAt:        now,
			}
			if _, insErr := d.volumes.InsertOne(ctx, rec); insErr != nil {
				return fmt.Errorf("insert volume %d: %w", vid, insErr)
			}
		} else if findErr != nil {
			return fmt.Errorf("query volume %d: %w", vid, findErr)
		} else if existing.StoreURL != d.cfg.StoreURL {
			// Keep volume store target synced with configured STORE_URL
			_, _ = d.volumes.UpdateOne(
				ctx,
				bson.M{"_id": vid},
				bson.M{"$set": bson.M{
					"store_url":  d.cfg.StoreURL,
					"store_node": d.cfg.StoreNodeName,
				}},
			)
		}
	}

	log.Printf("[INFO] Directory MongoDB initialized (db=%s, store_url=%s, volumes=%v)",
		d.cfg.MongoDB, d.cfg.StoreURL, d.cfg.DefaultVolumeIDs)
	return nil
}

func (d *DB) NextPhotoID(ctx context.Context) (uint64, error) {
	var res struct {
		Seq int64 `bson:"seq"`
	}
	err := d.counters.FindOneAndUpdate(
		ctx,
		bson.M{"_id": "photo_id"},
		bson.M{"$inc": bson.M{"seq": int64(1)}},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After),
	).Decode(&res)
	if err != nil {
		return 0, err
	}
	return uint64(res.Seq), nil
}

func (d *DB) PickWriteVolume(ctx context.Context) (*VolumeRecord, error) {
	filter := bson.M{
		"write_enabled": true,
		"$expr":         bson.M{"$lt": bson.A{"$current_size_bytes", "$max_size_bytes"}},
	}
	cur, err := d.volumes.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "volume_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)

	var candidates []VolumeRecord
	if err := cur.All(ctx, &candidates); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	d.rrMu.Lock()
	chosen := candidates[d.rrIdx%len(candidates)]
	d.rrIdx++
	d.rrMu.Unlock()
	return &chosen, nil
}

func (d *DB) GetVolume(ctx context.Context, volumeID int) (*VolumeRecord, error) {
	var rec VolumeRecord
	err := d.volumes.FindOne(ctx, bson.M{"_id": volumeID}).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (d *DB) ListVolumes(ctx context.Context) ([]VolumeRecord, error) {
	cur, err := d.volumes.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "volume_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)

	vols := make([]VolumeRecord, 0)
	if err := cur.All(ctx, &vols); err != nil {
		return nil, err
	}
	return vols, nil
}

func (d *DB) UpdateVolumeAfterWrite(ctx context.Context, volumeID int, newFileSize int64) {
	vol, _ := d.GetVolume(ctx, volumeID)
	writeEnabled := true
	if vol != nil && newFileSize >= vol.MaxSizeBytes {
		writeEnabled = false
	}
	_, _ = d.volumes.UpdateOne(
		ctx,
		bson.M{"_id": volumeID},
		bson.M{
			"$inc": bson.M{"photo_count": int64(1)},
			"$set": bson.M{
				"current_size_bytes": newFileSize,
				"write_enabled":      writeEnabled,
			},
		},
	)
}

func (d *DB) UpdateVolumeAfterDelete(ctx context.Context, volumeID int) {
	_, _ = d.volumes.UpdateOne(
		ctx,
		bson.M{"_id": volumeID},
		bson.M{"$inc": bson.M{"photo_count": int64(-1)}},
	)
}

func (d *DB) UpdateVolumeAfterCompact(ctx context.Context, volumeID int, newSize int64, activeNeedles int) {
	vol, _ := d.GetVolume(ctx, volumeID)
	maxSize := d.cfg.VolumeMaxSizeBytes
	if vol != nil {
		maxSize = vol.MaxSizeBytes
	}
	_, _ = d.volumes.UpdateOne(
		ctx,
		bson.M{"_id": volumeID},
		bson.M{
			"$set": bson.M{
				"current_size_bytes": newSize,
				"photo_count":        int64(activeNeedles),
				"write_enabled":      newSize < maxSize,
			},
		},
	)
}

func (d *DB) InsertPhoto(ctx context.Context, rec PhotoRecord) (PhotoRecord, error) {
	rec.ID = rec.PhotoID
	rec.Deleted = false
	rec.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := d.photos.InsertOne(ctx, rec); err != nil {
		return PhotoRecord{}, err
	}
	return rec, nil
}

func (d *DB) GetPhoto(ctx context.Context, photoID uint64) (*PhotoRecord, error) {
	var rec PhotoRecord
	err := d.photos.FindOne(ctx, bson.M{"_id": photoID, "deleted": false}).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (d *DB) ListPhotos(ctx context.Context, limit, skip int64) ([]PhotoRecord, error) {
	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(skip).
		SetLimit(limit)
	cur, err := d.photos.Find(ctx, bson.M{"deleted": false}, opts)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)

	out := make([]PhotoRecord, 0)
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (d *DB) MarkPhotoDeleted(ctx context.Context, photoID uint64) (bool, error) {
	res, err := d.photos.UpdateOne(
		ctx,
		bson.M{"_id": photoID, "deleted": false},
		bson.M{"$set": bson.M{
			"deleted":    true,
			"deleted_at": time.Now().UTC().Format(time.RFC3339Nano),
		}},
	)
	if err != nil {
		return false, err
	}
	return res.ModifiedCount > 0, nil
}

func (d *DB) HealthAndStats(ctx context.Context) map[string]any {
	if err := d.client.Ping(ctx, nil); err != nil {
		return map[string]any{
			"status":   "error",
			"database": d.cfg.MongoDB,
			"error":    err.Error(),
		}
	}
	active, _ := d.photos.CountDocuments(ctx, bson.M{"deleted": false})
	deleted, _ := d.photos.CountDocuments(ctx, bson.M{"deleted": true})
	vols, _ := d.volumes.CountDocuments(ctx, bson.M{})
	return map[string]any{
		"status":         "ok",
		"database":       d.cfg.MongoDB,
		"active_photos":  active,
		"deleted_photos": deleted,
		"volumes":        vols,
	}
}

func (d *DB) Close(ctx context.Context) error {
	return d.client.Disconnect(ctx)
}
