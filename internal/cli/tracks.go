package cli

import (
	"encoding/json"

	"github.com/spf13/cobra"

	"powerhour/internal/render"
	"powerhour/internal/tools"
)

func newTracksCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tracks <video>",
		Short: "List a video's sound tracks as JSON, marking the one a render takes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			status, err := tools.Ensure(cmd.Context(), "ffmpeg")
			if err != nil {
				return err
			}
			ffprobe := status.Paths["ffprobe"]
			if ffprobe == "" {
				ffprobe = "ffprobe"
			}
			tracks, err := render.AudioTracks(cmd.Context(), ffprobe, args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(tracks)
		},
	}
}
